package discord

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestToDiscord(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain text", "All good.", "All good."},
		{"emphasis Discord shares", "**bold** *it* _it_ ~~gone~~ ***both***", "**bold** *it* _it_ ~~gone~~ ***both***"},
		{"double underscore is underline in Discord", "__bold__ and a__b__c", "**bold** and a__b__c"},
		{"headings down to level three", "# One\n## Two\n### Three ###", "# One\n## Two\n### Three"},
		{"deeper headings become bold lines", "#### Four\n###### Six with **bold**", "**Four**\n**Six with bold**"},
		{"not a heading", "#123 is fixed", "#123 is fixed"},
		{"the blank line after a heading goes", "## Risk\n\n**low** (0.10)", "## Risk\n**low** (0.10)"},
		{"blank lines collapse", "\n\none\n\n\n\ntwo\n\n", "one\n\ntwo"},
		{"windows line ends", "one\r\ntwo\rthree", "one\ntwo\nthree"},

		{"link", "see [the PR](https://forge.example.com/pulls/7)", "see [the PR](https://forge.example.com/pulls/7)"},
		{"link title is dropped", `[PR](https://x.example/7 "Fix")`, "[PR](https://x.example/7)"},
		{"link whose label is the target", "[https://x.example](https://x.example)", "https://x.example"},
		{"link whose label is another URL", "[https://safe.example](https://x.example)", "https://x.example"},
		{"link without a label", "[](https://x.example)", "https://x.example"},
		{"relative link", "[the guide](docs/guide.md) and [docs/x.md](docs/x.md)", "the guide (docs/guide.md) and docs/x.md"},
		{"mail link", "[Ana](mailto:ana@example.com) [ana@example.com](mailto:ana@example.com)", "Ana (ana@example.com) ana@example.com"},
		{"image", "![diagram](https://x.example/d.png) ![](https://x.example/e.png)", "[diagram](https://x.example/d.png) https://x.example/e.png"},
		{"autolink and bare URL stay", "<https://x.example/a> https://x.example/__init__.py", "<https://x.example/a> https://x.example/__init__.py"},
		{"underscores in a link target", "[init](https://x.example/__init__.py)", "[init](https://x.example/__init__.py)"},

		{"bullets", "- one\n* two\n+ three", "- one\n- two\n- three"},
		{"nested bullets", "- one\n  - two\n\t- three", "- one\n  - two\n  - three"},
		{"ordered", "1. one\n2) two", "1. one\n2. two"},
		{"tasks", "- [ ] todo\n- [x] done\n- [X] done too", "- ☐ todo\n- ☑ done\n- ☑ done too"},
		{"bold line is not a bullet", "**Summary**", "**Summary**"},
		{"rule", "above\n\n---\n\nbelow\n***\n_ _ _", "above\n\n──────────\n\nbelow\n──────────\n──────────"},

		{"quote", "> one\n>two", "> one\n> two"},
		{"nested quote is flattened", ">> deep\n> > deeper", "> deep\n> deeper"},
		{"empty quote line", "> one\n>\n> two", "> one\n> " + zwsp + "\n> two"},
		{"quote with a list", "> - item", "> - item"},

		{"code span is verbatim", "run `a __b__ || c` now", "run `a __b__ || c` now"},
		{"double backtick span", "``a ` b`` __x__", "``a ` b`` **x**"},
		{"unmatched backtick", "a ` b __c__", "a ` b **c**"},
		{"spoiler bars are escaped", "a || b || c", `a \|\| b \|\| c`},

		{"code block keeps its language", "```go\nx := 1\n```", "```go\nx := 1\n```"},
		{"code block is verbatim", "```\n# not a heading\n- [ ] __x__\n\n\n| a | b |\n```", "```\n# not a heading\n- [ ] __x__\n\n\n| a | b |\n```"},
		{"info string beyond the language is dropped", "```yaml title=kojo.yaml\na: 1\n```", "```yaml\na: 1\n```"},
		{"tilde fence", "~~~sh\nls\n~~~", "```sh\nls\n```"},
		{"backticks inside a tilde fence", "~~~\na ``` b\n~~~", "```\na `" + zwsp + "`` b\n```"},
		{"longer fence", "````\n```\ninner\n```\n````", "```\n`" + zwsp + "``\ninner\n`" + zwsp + "``\n```"},
		{"unclosed code block is closed", "```\nx", "```\nx\n```"},
		{"one-line triple backticks are a span", "```x``` __y__", "```x``` **y**"},
		{"text right after a code block", "```\nx\n```\nafter", "```\nx\n```\nafter"},

		{
			"table becomes an aligned code block",
			"| File | Lines |\n|:-----|------:|\n| `add.sh` | **1** |\n| a\\|b | 22 |\nafter",
			"```\nFile    Lines\n──────  ─────\nadd.sh  1\na|b     22\n```\nafter",
		},
		{"a row without a separator is text", "| not | a table |", `| not | a table |`},
		{"mentions are left to allowed_mentions", "@everyone <@123> <@&456> <#789>", "@everyone <@123> <@&456> <#789>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, toDiscord(tt.in))
		})
	}
}

// What a finished session posts: headings, a list, links and a code block.
func TestToDiscordReport(t *testing.T) {
	t.Parallel()
	in := strings.Join([]string{
		"**The session stopped early:** the budget ran out",
		"",
		"## Goal critic",
		"",
		"- [x] `sh test.sh` passes",
		"- [ ] no files outside `src/`",
		"",
		"## Risk",
		"",
		"**low** (0.10) — docs only",
		"",
		"Opened [#7](https://forge.example.com/acme/api/pulls/7).",
		"",
		"```json",
		`{"name": "nightly"}`,
		"```",
	}, "\n")
	want := strings.Join([]string{
		"**The session stopped early:** the budget ran out",
		"",
		"## Goal critic",
		"- ☑ `sh test.sh` passes",
		"- ☐ no files outside `src/`",
		"",
		"## Risk",
		"**low** (0.10) — docs only",
		"",
		"Opened [#7](https://forge.example.com/acme/api/pulls/7).",
		"",
		"```json",
		`{"name": "nightly"}`,
		"```",
	}, "\n")
	assert.Equal(t, want, toDiscord(in))
	assert.Equal(t, want, toDiscord(want), "converting twice changes nothing")
}

func TestSplitMessageShortAndEmpty(t *testing.T) {
	t.Parallel()
	assert.Nil(t, splitMessage("", 2000))
	assert.Nil(t, splitMessage(" \n\n ", 2000))
	assert.Equal(t, []string{"hello"}, splitMessage("\nhello\n", 2000))
	exact := strings.Repeat("x", 2000)
	assert.Equal(t, []string{exact}, splitMessage(exact, 2000))
}

func TestSplitMessageCutsAtABlankLine(t *testing.T) {
	t.Parallel()
	para := strings.TrimSpace(strings.Repeat("word ", 30)) // 149 characters
	text := strings.TrimSpace(strings.Repeat(para+"\n\n", 6))

	chunks := splitMessage(text, 500)
	require.Greater(t, len(chunks), 1)
	for _, c := range chunks {
		assert.LessOrEqual(t, units(c), 500)
		assert.False(t, strings.HasPrefix(c, "\n") || strings.HasSuffix(c, "\n"), "no blank line at an edge")
		assert.Zero(t, len(c)%len(para+"\n\n")-len(para), "cut between paragraphs, not inside one")
	}
	assert.Equal(t, text, strings.Join(chunks, "\n\n"), "nothing is lost")
}

func TestSplitMessageReopensACodeBlockWithItsLanguage(t *testing.T) {
	t.Parallel()
	code := strings.TrimSuffix(strings.Repeat("fmt.Println(\"a line of code\")\n", 40), "\n")
	text := "Before.\n\n```go\n" + code + "\n```\n\nAfter."

	chunks := splitMessage(text, 400)
	require.Greater(t, len(chunks), 2)
	var body []string
	for i, c := range chunks {
		assert.LessOrEqual(t, units(c), 400, "part %d", i)
		assert.Zero(t, strings.Count(c, fence)%2, "part %d closes what it opens: %q", i, c)
		lines := strings.Split(c, "\n")
		for j, l := range lines {
			if l == "```go" {
				assert.NotEqual(t, len(lines)-1, j, "a part does not end on an opening fence")
				continue
			}
			if l != fence {
				body = append(body, l)
			}
		}
	}
	// Every part that carries code opens it as Go.
	for i, c := range chunks[1 : len(chunks)-1] {
		assert.True(t, strings.HasPrefix(c, "```go\n"), "part %d: %q", i+1, c[:10])
	}
	want := append([]string{"Before.", ""}, strings.Split(code, "\n")...)
	want = append(want, "", "After.")
	assert.Equal(t, strings.Join(want, "\n"), strings.Join(body, "\n"), "the text and the code are all there, in order")
}

func TestSplitMessageMovesALateCodeBlockToTheNextMessage(t *testing.T) {
	t.Parallel()
	intro := strings.TrimSpace(strings.Repeat("An introduction that fills most of the message. ", 6)) // ~290
	code := "```sh\n" + strings.Repeat("echo one line of shell\n", 8) + "```"                         // ~190
	chunks := splitMessage(intro+"\n"+code, 400)

	require.Len(t, chunks, 2)
	assert.Equal(t, intro, chunks[0], "the block is not cut in two just to fill the first message")
	assert.Equal(t, code, chunks[1])
}

func TestSplitMessageCutsALongLine(t *testing.T) {
	t.Parallel()
	line := strings.TrimSpace(strings.Repeat("word ", 300)) // 1,499 characters, no newline
	chunks := splitMessage(line, 400)
	require.Greater(t, len(chunks), 3)
	for _, c := range chunks {
		assert.LessOrEqual(t, units(c), 400)
		assert.True(t, strings.HasPrefix(c, "word") && strings.HasSuffix(c, "word"), "cut at a space")
	}
	assert.Equal(t, line, strings.Join(chunks, " "))

	// Without a space to cut at, it cuts anywhere.
	solid := strings.Repeat("x", 1000)
	chunks = splitMessage(solid, 400)
	assert.Equal(t, solid, strings.Join(chunks, ""))
}

func TestSplitMessageCountsUTF16Units(t *testing.T) {
	t.Parallel()
	// An emoji outside the basic plane is two units long.
	text := strings.Repeat("🏭", 1500)
	require.Equal(t, 3000, units(text))
	chunks := splitMessage(text, 2000)
	require.Len(t, chunks, 2)
	for _, c := range chunks {
		assert.LessOrEqual(t, units(c), 2000)
		assert.Zero(t, units(c)%2, "no emoji is cut in half")
	}
	assert.Equal(t, text, strings.Join(chunks, ""))
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "short", truncate("short", 80))
	assert.Equal(t, "abcd…", truncate("abcdefgh", 5))
	assert.Equal(t, "ab…", truncate("ab cdefgh", 4), "no space before the ellipsis")
	assert.Equal(t, "🏭…", truncate("🏭🏭🏭", 4))
}

func TestStripMention(t *testing.T) {
	t.Parallel()
	const bot = "900"
	tests := []struct{ in, want string }{
		{"<@900> fix it", "fix it"},
		{"<@!900> fix it", "fix it"},
		{"<@900>: fix it", "fix it"},
		{"<@900>, fix it", "fix it"},
		{"  <@900>   fix it  ", "fix it"},
		{"please <@900> fix it", "please fix it"},
		{"fix it <@900>", "fix it"},
		{"<@900> ask <@901>", "ask <@901>"},
		{"<@900> <@900> twice", "twice"},
		{"<@9000> is someone else", "<@9000> is someone else"},
		{"a: b", "a: b"},
		{"<@900>", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, stripMention(tt.in, bot), tt.in)
	}
	assert.Equal(t, "<@900> hi", stripMention(" <@900> hi ", ""), "without knowing its ID the bot strips nothing")
}

func TestNameMentions(t *testing.T) {
	t.Parallel()
	names := map[string]string{"901": "Bo", "902": ""}
	assert.Equal(t, "ask @Bo and <@902> and <@903>", nameMentions("ask <@901> and <@902> and <@903>", names))
	assert.Equal(t, "ask <@901>", nameMentions("ask <@901>", nil))
}

func TestEscapeInline(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `Merge \*now\* into \_main\_? \~\~no\~\~ `+"\\`x\\`"+` \|\|a\|\| \\`,
		escapeInline("Merge *now* into _main_? ~~no~~ `x` ||a|| \\"))
}
