package slack

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Slack's limits, in characters. Lengths are counted in UTF-16 code units,
// which is never less than the number of characters, so a text that fits
// here fits whichever way Slack counts.
const (
	maxSectionText = 3000 // text of one section block
	maxHeaderText  = 150  // text of a header block
	maxButtonText  = 75   // label of a button
	maxContextText = 3000 // text of one context element
	maxFallback    = 4000 // top-level text next to blocks; Slack recommends 4,000
	// maxSections is how many section blocks one message carries: 13 × 3,000
	// stays under the 40,000 characters Slack accepts in a message.
	maxSections = 13
)

const (
	stashMark = "\x00" // wraps the index of a stashed fragment
	boldMark  = "\x01" // stands for the * of bold until italics are done
	fence     = "```"
	ellipsis  = "…"
)

var (
	headingRe  = regexp.MustCompile(`^\s{0,3}#{1,6}\s+(.*?)(?:\s+#+)?\s*$`)
	bulletRe   = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	orderedRe  = regexp.MustCompile(`^(\s*)(\d+)[.)]\s+(.*)$`)
	taskRe     = regexp.MustCompile(`^\[([ xX])\]\s+(.*)$`)
	quoteRe    = regexp.MustCompile(`^\s{0,3}>\s?(.*)$`)
	ruleRe     = regexp.MustCompile(`^\s{0,3}(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	fenceRe    = regexp.MustCompile("^\\s*(`{3,}|~{3,})")
	tableSepRe = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$`)

	// Slack's own references, kept as they are: <@U123>, <#C123>, <#C123|name>.
	slackRefRe = regexp.MustCompile(`<(?:@[UW][A-Z0-9]+|#[CG][A-Z0-9]+(?:\|[^<>|]*)?)>`)
	linkRe     = regexp.MustCompile(`!?\[([^\]\n]*)\]\(\s*<?([^\s<>()]+)>?(?:\s+"[^"\n]*")?\s*\)`)
	autolinkRe = regexp.MustCompile(`<((?:https?://|mailto:)[^\s<>|]+)>`)

	boldItalicRe = regexp.MustCompile(`\*\*\*(\S(?:[^\n]*?\S)?)\*\*\*`)
	boldStarRe   = regexp.MustCompile(`\*\*(\S(?:[^\n]*?\S)?)\*\*`)
	boldUnderRe  = regexp.MustCompile(`(^|[^\w_])__([^\s_](?:[^\n]*?[^\s_])?)__`)
	italicStarRe = regexp.MustCompile(`(^|[^\\*\w])\*([^\s*](?:[^*\n]*?[^\s*])?)\*`)
	strikeRe     = regexp.MustCompile(`~~(\S(?:[^\n]*?\S)?)~~`)
	stashRe      = regexp.MustCompile(stashMark + `(\d+)` + stashMark)

	// Incoming text.
	inMentionRe = regexp.MustCompile(`<@([UW][A-Z0-9]+)(?:\|[^>]*)?>`)
	inChannelRe = regexp.MustCompile(`<#[CG][A-Z0-9]+\|([^>]+)>`)
	inLinkRe    = regexp.MustCompile(`<((?:https?://|mailto:)[^|>\s]+)(?:\|([^>]*))?>`)
)

// toMrkdwn converts Markdown to Slack's mrkdwn. Bold, italics, strikethrough,
// links, headings (bold lines), lists and block quotes are translated; code
// spans and fenced code are kept verbatim; tables become code blocks, since
// Slack has none. &, < and > are escaped as Slack requires, except in the
// user and channel references Slack itself understands (<@U123>, <#C123>).
// Broadcasts such as <!channel> are escaped and do not notify anyone.
func toMrkdwn(md string) string {
	md = strings.NewReplacer("\r\n", "\n", "\r", "\n", stashMark, "", boldMark, "").Replace(md)
	lines := strings.Split(md, "\n")
	out := make([]string, 0, len(lines))

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		if m := fenceRe.FindStringSubmatch(line); m != nil {
			// A fenced block: everything up to the closing fence is code.
			// The language tag is dropped, Slack would print it.
			out = append(out, fence)
			for i++; i < len(lines) && !closesFence(lines[i], m[1]); i++ {
				out = append(out, escapeText(lines[i]))
			}
			out = append(out, fence)
			continue
		}

		if isTableRow(line) && i+1 < len(lines) && isTableRow(lines[i+1]) && tableSepRe.MatchString(lines[i+1]) {
			out = append(out, fence)
			for ; i < len(lines) && isTableRow(lines[i]); i++ {
				out = append(out, escapeText(strings.TrimSpace(lines[i])))
			}
			i--
			out = append(out, fence)
			continue
		}

		out = append(out, convertLine(line))
	}
	return strings.Join(out, "\n")
}

// convertLine converts one line that is not inside a code block.
func convertLine(line string) string {
	if strings.TrimSpace(line) == "" {
		return ""
	}
	if ruleRe.MatchString(line) {
		return "──────────"
	}
	if m := headingRe.FindStringSubmatch(line); m != nil {
		// The whole heading is bold, so bold inside it would end it early.
		text := strings.TrimSpace(convertInline(strings.NewReplacer("**", "", "__", "").Replace(m[1])))
		if text == "" {
			return ""
		}
		return "*" + text + "*"
	}
	if m := quoteRe.FindStringSubmatch(line); m != nil {
		return strings.TrimRight("> "+convertLine(m[1]), " ")
	}
	if m := bulletRe.FindStringSubmatch(line); m != nil {
		item := m[2]
		if t := taskRe.FindStringSubmatch(item); t != nil {
			box := "☐ "
			if t[1] != " " {
				box = "☑ "
			}
			return m[1] + "• " + box + convertInline(t[2])
		}
		return m[1] + "• " + convertInline(item)
	}
	if m := orderedRe.FindStringSubmatch(line); m != nil {
		return m[1] + m[2] + ". " + convertInline(m[3])
	}
	return convertInline(line)
}

// convertInline converts the inline Markdown of one line, leaving code spans
// untouched.
func convertInline(s string) string {
	var b strings.Builder
	for s != "" {
		open := strings.IndexByte(s, '`')
		if open < 0 {
			break
		}
		ticks := countPrefix(s[open:], '`')
		rest := s[open+ticks:]
		end := closingTicks(rest, ticks)
		if end < 0 {
			// Unmatched backticks are plain text.
			b.WriteString(convertText(s[:open+ticks]))
			s = rest
			continue
		}
		b.WriteString(convertText(s[:open]))
		code := rest[:end]
		if ticks > 1 {
			code = strings.TrimSpace(code)
		}
		b.WriteString("`" + escapeText(code) + "`")
		s = rest[end+ticks:]
	}
	b.WriteString(convertText(s))
	return b.String()
}

// convertText converts inline Markdown that holds no code span.
func convertText(s string) string {
	if s == "" {
		return ""
	}
	var stash []string
	hold := func(v string) string {
		stash = append(stash, v)
		return stashMark + strconv.Itoa(len(stash)-1) + stashMark
	}

	// Fragments whose angle brackets must survive the escaping below.
	s = slackRefRe.ReplaceAllStringFunc(s, hold)
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := linkRe.FindStringSubmatch(m)
		return hold(slackLink(sub[2], sub[1]))
	})
	s = autolinkRe.ReplaceAllStringFunc(s, func(m string) string {
		return hold(slackLink(autolinkRe.FindStringSubmatch(m)[1], ""))
	})

	s = escapeText(s)

	s = boldItalicRe.ReplaceAllString(s, boldMark+"_${1}_"+boldMark)
	s = boldStarRe.ReplaceAllString(s, boldMark+"${1}"+boldMark)
	s = boldUnderRe.ReplaceAllString(s, "${1}"+boldMark+"${2}"+boldMark)
	s = italicStarRe.ReplaceAllString(s, "${1}_${2}_")
	s = strikeRe.ReplaceAllString(s, "~${1}~")
	s = strings.ReplaceAll(s, boldMark, "*")

	return stashRe.ReplaceAllStringFunc(s, func(m string) string {
		i, err := strconv.Atoi(strings.Trim(m, stashMark))
		if err != nil || i >= len(stash) {
			return ""
		}
		return stash[i]
	})
}

// slackLink renders a Markdown link. Slack only links absolute URLs, so a
// relative target is written out next to its label.
func slackLink(target, label string) string {
	label = strings.TrimSpace(strings.NewReplacer("**", "", "__", "", "`", "").Replace(label))
	absolute := strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:")
	if !absolute {
		if label == "" || label == target {
			return escapeText(target)
		}
		return escapeText(label) + " (" + escapeText(target) + ")"
	}
	target = strings.ReplaceAll(escapeText(target), "|", "%7C")
	if label == "" || label == target {
		return "<" + target + ">"
	}
	return "<" + target + "|" + escapeText(label) + ">"
}

// escapeText escapes the three characters Slack treats as control characters.
func escapeText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func closesFence(line, open string) bool {
	t := strings.TrimSpace(line)
	return len(t) >= len(open) && strings.Trim(t, open[:1]) == ""
}

func isTableRow(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "|") && strings.Count(t, "|") >= 2
}

func countPrefix(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// closingTicks finds the run of exactly n backticks that closes a code span
// and returns its offset in s, or -1.
func closingTicks(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := countPrefix(s[i:], '`')
		if run == n {
			return i
		}
		i += run
	}
	return -1
}

// units is the length of s in UTF-16 code units.
func units(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xFFFF {
			n++
		}
	}
	return n
}

// truncate shortens s to at most limit units, ending it with an ellipsis
// when something was cut.
func truncate(s string, limit int) string {
	if units(s) <= limit {
		return s
	}
	return strings.TrimRight(cutUnits(s, limit-1), " \n") + ellipsis
}

// cutUnits returns the longest prefix of s that is at most limit units long.
func cutUnits(s string, limit int) string {
	n := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if n+w > limit {
			return s[:i]
		}
		n += w
	}
	return s
}

// splitMrkdwn cuts mrkdwn into chunks of at most limit units. It cuts between
// lines, at a blank line when one is near, and inside a line only when the
// line alone is too long. A code block that spans a cut is closed at the end
// of one chunk and reopened at the start of the next.
func splitMrkdwn(s string, limit int) []string {
	s = strings.Trim(s, "\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if units(s) <= limit {
		return []string{s}
	}

	const reserve = len("\n" + fence) // room to close a code block
	budget := limit - reserve
	lineMax := budget - len(fence+"\n") // a line must fit next to a reopened fence

	type line struct {
		text string
		code bool // inside a code block, or one of its fences
	}
	var (
		chunks  []string
		cur     []line
		size    int  // units of cur joined with newlines
		inFence bool // the end of cur is inside a code block
	)
	emit := func(lines []line, closeFence bool) {
		for len(lines) > 0 && strings.TrimSpace(lines[0].text) == "" {
			lines = lines[1:]
		}
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1].text) == "" {
			lines = lines[:len(lines)-1]
		}
		if closeFence && len(lines) > 0 && lines[len(lines)-1].text == fence {
			// The block was only just opened: move the fence to the next chunk.
			lines, closeFence = lines[:len(lines)-1], false
		}
		if len(lines) == 0 {
			return
		}
		parts := make([]string, len(lines))
		for i, l := range lines {
			parts[i] = l.text
		}
		text := strings.Join(parts, "\n")
		if closeFence {
			text += "\n" + fence
		}
		chunks = append(chunks, text)
	}
	measure := func(lines []line) int {
		n := 0
		for i, l := range lines {
			if i > 0 {
				n++
			}
			n += units(l.text)
		}
		return n
	}
	flush := func() {
		// Prefer to cut at a blank line in the second half of the chunk.
		if !inFence {
			for j := len(cur) - 1; j > 0; j-- {
				if cur[j].code || strings.TrimSpace(cur[j].text) != "" {
					continue
				}
				if measure(cur[:j]) < size/2 {
					break
				}
				rest := append([]line(nil), cur[j+1:]...)
				emit(cur[:j], false)
				cur, size = rest, measure(rest)
				return
			}
		}
		emit(cur, inFence)
		cur, size = nil, 0
		if inFence {
			cur, size = []line{{text: fence, code: true}}, len(fence)
		}
	}

	for _, raw := range strings.Split(s, "\n") {
		for _, piece := range wrapLine(raw, lineMax) {
			isFence := piece == fence
			closing := isFence && inFence
			for !closing && len(cur) > 0 && size+1+units(piece) > budget {
				before := len(cur)
				flush()
				if len(cur) >= before {
					break
				}
			}
			if len(cur) > 0 {
				size++
			}
			cur = append(cur, line{text: piece, code: inFence || isFence})
			size += units(piece)
			if isFence {
				inFence = !inFence
			}
		}
	}
	emit(cur, inFence)
	return chunks
}

// wrapLine cuts a line longer than limit units into pieces, at a space when
// there is one in the second half of the piece.
func wrapLine(s string, limit int) []string {
	if units(s) <= limit {
		return []string{s}
	}
	var out []string
	for units(s) > limit {
		head := cutUnits(s, limit)
		if head == "" {
			// limit is smaller than one character: take it anyway.
			_, w := utf8.DecodeRuneInString(s)
			head = s[:w]
		}
		if sp := strings.LastIndexByte(head, ' '); sp > len(head)/2 {
			head = head[:sp]
		}
		out = append(out, head)
		s = strings.TrimPrefix(s[len(head):], " ")
	}
	if s != "" {
		out = append(out, s)
	}
	return out
}

// fromSlackText turns the text of an incoming Slack message into plain
// Markdown: links and channel references are unwrapped and the entities
// Slack escapes are restored. User mentions stay as <@U123>.
func fromSlackText(s string) string {
	s = inChannelRe.ReplaceAllString(s, "#${1}")
	s = inLinkRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := inLinkRe.FindStringSubmatch(m)
		target, label := sub[1], sub[2]
		if address, ok := strings.CutPrefix(target, "mailto:"); ok && (label == "" || label == address) {
			return address
		}
		bare := strings.TrimPrefix(strings.TrimPrefix(target, "https://"), "http://")
		if label == "" || label == target || label == bare {
			// Slack links what the user typed: example.com → <http://example.com|example.com>.
			return target
		}
		return "[" + label + "](" + target + ")"
	})
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace(s)
}

// stripMention removes the mentions of the bot from an incoming text. When
// the bot's user ID is not known, the mention the text starts with is removed.
func stripMention(text, botUserID string) string {
	var (
		b       strings.Builder
		last    int
		leading bool
	)
	for _, loc := range inMentionRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := loc[0], loc[1]
		atStart := strings.TrimSpace(text[:start]) == ""
		if botUserID == "" && !atStart {
			break
		}
		if botUserID != "" && text[loc[2]:loc[3]] != botUserID {
			continue
		}
		b.WriteString(text[last:start])
		// "ask <@BOT> why" keeps one of the two spaces around the mention.
		if start > 0 && text[start-1] == ' ' && end < len(text) && text[end] == ' ' {
			end++
		}
		last = end
		leading = leading || atStart
		if botUserID == "" {
			break
		}
	}
	b.WriteString(text[last:])
	text = strings.TrimSpace(b.String())
	if leading {
		// "@kojo: fix it" and "@kojo, fix it" read the same as "@kojo fix it".
		text = strings.TrimSpace(strings.TrimLeft(text, ":,"))
	}
	return text
}
