package discord

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Discord's limits, in characters. Lengths are counted in UTF-16 code units,
// which is never less than the number of characters, so a text that fits
// here fits whichever way Discord counts.
const (
	maxContent  = 2000 // content of one message
	maxLabel    = 80   // label of a button
	maxCustomID = 100  // custom_id of a button
	// maxLanguage is the longest language tag kept on a code block. It
	// bounds the line a block is reopened with when a message is split.
	maxLanguage = 20
)

const (
	stashMark = "\x00" // wraps the index of a stashed fragment
	fence     = "```"
	ellipsis  = "…"
	rule      = "──────────"
	// zwsp is a zero-width space. It keeps Discord from reading three
	// backticks inside a code block as the end of the block.
	zwsp = "\u200b"
)

var (
	headingRe  = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$`)
	bulletRe   = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	orderedRe  = regexp.MustCompile(`^(\s*)(\d+)[.)]\s+(.*)$`)
	taskRe     = regexp.MustCompile(`^\[([ xX])\]\s+(.*)$`)
	quoteRe    = regexp.MustCompile(`^\s{0,3}>[>\s]*(.*)$`)
	ruleRe     = regexp.MustCompile(`^\s{0,3}(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	tableSepRe = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$`)
	languageRe = regexp.MustCompile(`^[\w+#.-]+`)

	linkRe      = regexp.MustCompile(`!?\[([^\]\n]*)\]\(\s*<?([^\s<>()]+)>?(?:\s+"[^"\n]*")?\s*\)`)
	urlRe       = regexp.MustCompile(`https?://[^\s<>]+`)
	boldUnderRe = regexp.MustCompile(`(^|[^\w\\])__([^\s_](?:[^\n]*?[^\s_])?)__`)
	stashRe     = regexp.MustCompile(stashMark + `(\d+)` + stashMark)

	// Incoming text: <@123> and the older <@!123>.
	mentionRe = regexp.MustCompile(`<@!?(\d+)>`)
)

// toDiscord converts the Markdown kōjō writes to the Markdown Discord
// renders. The two mostly agree; what differs is translated:
//
//   - Headings exist down to level three; deeper ones become bold lines.
//   - There are no tables: a table becomes a code block with aligned columns.
//   - __text__ is underline in Discord, so it is written as **text**.
//   - A link needs an absolute http(s) target and a label that is not itself
//     a link; other links are written out as text. Images become links.
//   - Lists use "-" and "1."; task items get a ballot box; nested block
//     quotes are flattened; horizontal rules become a line of dashes.
//   - Runs of blank lines collapse into one, since Discord shows each.
//
// Code spans and fenced code are kept verbatim, with their language.
// Mentions are left alone: they are kept from notifying anyone by the
// allowed_mentions every message is sent with.
func toDiscord(md string) string {
	md = strings.NewReplacer("\r\n", "\n", "\r", "\n", stashMark, "").Replace(md)
	lines := strings.Split(md, "\n")
	out := make([]string, 0, len(lines))

	// gap is true at the start, after a blank line and after a heading:
	// places where a further blank line adds nothing.
	gap := true
	add := func(s string, heading bool) {
		if strings.TrimSpace(s) == "" {
			if !gap {
				out = append(out, "")
				gap = true
			}
			return
		}
		out = append(out, s)
		gap = heading
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		if marker, language, ok := opensFence(line); ok {
			// A fenced block: everything up to the closing fence is code.
			out = append(out, fence+language)
			for i++; i < len(lines) && !closesFence(lines[i], marker); i++ {
				out = append(out, guardFence(lines[i]))
			}
			out = append(out, fence)
			gap = false
			continue
		}

		if isTableRow(line) && i+1 < len(lines) && isTableRow(lines[i+1]) && tableSepRe.MatchString(lines[i+1]) {
			start := i
			for i < len(lines) && isTableRow(lines[i]) {
				i++
			}
			out = append(out, renderTable(lines[start:i])...)
			i--
			gap = false
			continue
		}

		text, heading := convertLine(line)
		add(text, heading)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return strings.Join(out, "\n")
}

// convertLine converts one line that is not inside a code block. heading is
// true when the result is a Discord heading.
func convertLine(line string) (text string, heading bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}
	if ruleRe.MatchString(line) {
		return rule, false
	}
	if m := headingRe.FindStringSubmatch(line); m != nil {
		text := strings.TrimSpace(convertInline(m[2]))
		if text == "" {
			return "", false
		}
		if level := len(m[1]); level <= 3 {
			return strings.Repeat("#", level) + " " + text, true
		}
		// The whole line is bold, so bold inside it would end it early.
		return "**" + strings.ReplaceAll(text, "**", "") + "**", false
	}
	if m := quoteRe.FindStringSubmatch(line); m != nil {
		inner, _ := convertLine(m[1])
		if inner == "" {
			// A bare ">" is not a quote in Discord.
			inner = zwsp
		}
		return "> " + inner, false
	}
	if m := bulletRe.FindStringSubmatch(line); m != nil {
		indent, item := listIndent(m[1]), m[2]
		if t := taskRe.FindStringSubmatch(item); t != nil {
			box := "☐ "
			if t[1] != " " {
				box = "☑ "
			}
			return indent + "- " + box + convertInline(t[2]), false
		}
		return indent + "- " + convertInline(item), false
	}
	if m := orderedRe.FindStringSubmatch(line); m != nil {
		return listIndent(m[1]) + m[2] + ". " + convertInline(m[3]), false
	}
	return convertInline(line), false
}

// listIndent is the indentation of a list item, with tabs as two spaces:
// Discord nests a list by two spaces per level.
func listIndent(s string) string { return strings.ReplaceAll(s, "\t", "  ") }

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
		b.WriteString(s[open : open+ticks+end+ticks])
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

	// Links and bare URLs are set aside: a URL may hold "__" or "||".
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := linkRe.FindStringSubmatch(m)
		return hold(discordLink(sub[2], sub[1]))
	})
	s = urlRe.ReplaceAllStringFunc(s, hold)

	s = boldUnderRe.ReplaceAllString(s, "${1}**${2}**")
	// "||" on both sides of a text hides it as a spoiler.
	s = strings.ReplaceAll(s, "||", `\|\|`)

	return stashRe.ReplaceAllStringFunc(s, func(m string) string {
		i, err := strconv.Atoi(strings.Trim(m, stashMark))
		if err != nil || i >= len(stash) {
			return ""
		}
		return stash[i]
	})
}

// discordLink renders a Markdown link. Discord links [label](target) only
// when the target is an absolute http(s) URL and the label is not itself a
// URL; anything else is written out.
func discordLink(target, label string) string {
	label = strings.TrimSpace(label)
	if address, ok := strings.CutPrefix(target, "mailto:"); ok {
		if label == "" || label == address {
			return address
		}
		return label + " (" + address + ")"
	}
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		if label == "" || label == target {
			return target
		}
		return label + " (" + target + ")"
	}
	if label == "" || label == target || strings.Contains(label, "://") {
		return target
	}
	return "[" + label + "](" + target + ")"
}

// opensFence reports whether a line opens a fenced code block, with the
// fence it must be closed by and the block's language.
func opensFence(line string) (marker, language string, ok bool) {
	t := strings.TrimSpace(line)
	var c byte
	switch {
	case strings.HasPrefix(t, "```"):
		c = '`'
	case strings.HasPrefix(t, "~~~"):
		c = '~'
	default:
		return "", "", false
	}
	n := countPrefix(t, c)
	info := strings.TrimSpace(t[n:])
	if c == '`' && strings.Contains(info, "`") {
		// ```code``` on one line is a code span, not a block.
		return "", "", false
	}
	language = languageRe.FindString(info)
	if len(language) > maxLanguage {
		language = ""
	}
	return t[:n], language, true
}

func closesFence(line, marker string) bool {
	t := strings.TrimSpace(line)
	return len(t) >= len(marker) && strings.Trim(t, marker[:1]) == ""
}

// guardFence keeps a line of code from ending its block early.
func guardFence(line string) string {
	return strings.ReplaceAll(line, fence, "`"+zwsp+"``")
}

func isTableRow(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "|") && strings.Count(t, "|") >= 2
}

// renderTable turns the rows of a Markdown table (header, separator, body)
// into a code block with padded columns and a line under the header.
func renderTable(rows []string) []string {
	var cells [][]string
	var widths []int
	for i, row := range rows {
		if i == 1 {
			continue // the separator
		}
		cols := tableCells(row)
		for j, c := range cols {
			if j == len(widths) {
				widths = append(widths, 0)
			}
			widths[j] = max(widths[j], utf8.RuneCountInString(c))
		}
		cells = append(cells, cols)
	}

	format := func(cols []string) string {
		var b strings.Builder
		for j, w := range widths {
			c := ""
			if j < len(cols) {
				c = cols[j]
			}
			if j > 0 {
				b.WriteString("  ")
			}
			b.WriteString(c + strings.Repeat(" ", w-utf8.RuneCountInString(c)))
		}
		return strings.TrimRight(b.String(), " ")
	}

	out := []string{fence}
	for i, cols := range cells {
		out = append(out, format(cols))
		if i == 0 {
			under := make([]string, len(widths))
			for j, w := range widths {
				under[j] = strings.Repeat("─", max(w, 1))
			}
			out = append(out, strings.Join(under, "  "))
		}
	}
	return append(out, fence)
}

// tableCells splits a table row into its cells, as plain text: a code block
// shows emphasis markers and backticks literally, so they are dropped.
func tableCells(row string) []string {
	row = strings.TrimSpace(row)
	row = strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|")
	const escapedPipe = "\x01"
	row = strings.ReplaceAll(row, `\|`, escapedPipe)
	parts := strings.Split(row, "|")
	for i, p := range parts {
		p = strings.NewReplacer(escapedPipe, "|", "**", "", "`", "").Replace(p)
		parts[i] = strings.TrimSpace(p)
	}
	return parts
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

// oneLine joins the lines of s with spaces.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// escapeInline escapes the characters that start inline formatting, for a
// text that must be shown as it is.
func escapeInline(s string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "_", `\_`, "~", `\~`, "`", "\\`", "|", `\|`).Replace(s)
}

// fenceLine reports whether a line of converted text opens a code block.
// toDiscord writes every opening fence as ``` plus the language.
func fenceLine(s string) bool {
	return strings.HasPrefix(s, fence) && !strings.Contains(s[len(fence):], "`")
}

// splitMessage cuts converted text into messages of at most limit units. It
// cuts between lines: at a blank line when one is near, before a code block
// rather than inside it when the block starts late in the message, and
// inside a line only when the line alone is too long. A code block that
// spans a cut is closed at the end of one message and reopened, with its
// language, at the start of the next.
func splitMessage(s string, limit int) []string {
	s = strings.Trim(s, "\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if units(s) <= limit {
		return []string{s}
	}

	const reserve = len("\n" + fence) // room to close a code block
	budget := limit - reserve
	// A line must fit next to a reopened fence.
	lineMax := budget - len(fence) - maxLanguage - 1

	type line struct {
		text string
		code bool // inside a code block, or one of its fences
	}
	var (
		chunks []string
		cur    []line
		size   int    // units of cur joined with newlines
		open   string // the fence line of the code block the end of cur is in
	)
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
	emit := func(lines []line, closeFence bool) {
		for len(lines) > 0 && !lines[0].code && strings.TrimSpace(lines[0].text) == "" {
			lines = lines[1:]
		}
		for len(lines) > 0 && !lines[len(lines)-1].code && strings.TrimSpace(lines[len(lines)-1].text) == "" {
			lines = lines[:len(lines)-1]
		}
		if closeFence && len(lines) > 0 && fenceLine(lines[len(lines)-1].text) {
			// The block was only just opened: its fence goes to the next message.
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
	// cutAt ends the message before line j and starts the next one there,
	// or after it when line j is a blank line.
	cutAt := func(j int, skip bool) {
		from := j
		if skip {
			from++
		}
		rest := append([]line(nil), cur[from:]...)
		emit(cur[:j], false)
		cur, size = rest, measure(rest)
	}
	// flushAll ends the message with everything collected so far.
	flushAll := func() {
		emit(cur, open != "")
		cur, size = nil, 0
		if open != "" {
			cur, size = []line{{text: open, code: true}}, units(open)
		}
	}
	// flush ends the message at the best place near its end.
	flush := func() {
		if open == "" {
			// Prefer to cut at a blank line in the second half of the message.
			for j := len(cur) - 1; j > 0; j-- {
				if cur[j].code || strings.TrimSpace(cur[j].text) != "" {
					continue
				}
				if measure(cur[:j]) < size/2 {
					break
				}
				cutAt(j, true)
				return
			}
		} else {
			// Inside a code block that began in the second half: move the
			// whole block to the next message.
			for j := len(cur) - 1; j > 0; j-- {
				if !cur[j].code || !fenceLine(cur[j].text) {
					continue
				}
				if measure(cur[:j]) >= size/2 {
					cutAt(j, false)
					return
				}
				break
			}
		}
		flushAll()
	}

	for _, raw := range strings.Split(s, "\n") {
		for k, piece := range wrapLine(raw, lineMax) {
			if k > 0 && len(cur) > 0 {
				// The rest of a line that was too long: it starts a
				// message, since a line break here would split a sentence.
				flushAll()
			}
			opening := open == "" && fenceLine(piece)
			closing := open != "" && piece == fence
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
			cur = append(cur, line{text: piece, code: open != "" || opening})
			size += units(piece)
			switch {
			case opening:
				open = piece
			case closing:
				open = ""
			}
		}
	}
	emit(cur, open != "")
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

// stripMention removes the mentions of the bot from an incoming text.
func stripMention(text, botUserID string) string {
	if botUserID == "" {
		return strings.TrimSpace(text)
	}
	var (
		b       strings.Builder
		last    int
		leading bool
	)
	for _, loc := range mentionRe.FindAllStringSubmatchIndex(text, -1) {
		start, end := loc[0], loc[1]
		if text[loc[2]:loc[3]] != botUserID {
			continue
		}
		b.WriteString(text[last:start])
		// "ask <@BOT> why" keeps one of the two spaces around the mention.
		if start > 0 && text[start-1] == ' ' && end < len(text) && text[end] == ' ' {
			end++
		}
		last = end
		leading = leading || strings.TrimSpace(text[:start]) == ""
	}
	b.WriteString(text[last:])
	text = strings.TrimSpace(b.String())
	if leading {
		// "@kojo: fix it" and "@kojo, fix it" read the same as "@kojo fix it".
		text = strings.TrimSpace(strings.TrimLeft(text, ":,"))
	}
	return text
}

// nameMentions replaces the mentions of other users with @name, so that the
// text reads without knowing Discord's IDs. Unknown IDs stay as they are.
func nameMentions(text string, names map[string]string) string {
	if len(names) == 0 {
		return text
	}
	return mentionRe.ReplaceAllStringFunc(text, func(m string) string {
		if name := names[mentionRe.FindStringSubmatch(m)[1]]; name != "" {
			return "@" + name
		}
		return m
	})
}
