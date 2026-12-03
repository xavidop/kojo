package teams

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Limits, in UTF-16 code units, which is how Teams counts. Teams refuses a
// message of about 100 KB, counted after it turned the Markdown into its own
// markup, and asks bots to stay under 80 KB.
const (
	// maxMessageText is the Markdown one message carries: 24 KB as UTF-16,
	// which leaves the markup room to grow.
	maxMessageText = 12000
	// maxCardText is the approval text shown on a card.
	maxCardText = 4000
	// maxCardCodeLines is how many lines of one code block a card shows.
	maxCardCodeLines = 40
	maxSummary       = 200 // the notification text of a card
	maxButtonTitle   = 60
	// maxButtons is how many actions Teams shows on a card.
	maxButtons = 6
)

const (
	stashMark = "\x00" // wraps the index of a stashed fragment
	boldMark  = "\x01" // stands for the ** of bold until italics are done
	fence     = "```"
	maxFence  = 8  // backticks of the longest fence toTeams writes
	maxLang   = 24 // characters of a code block's language that are kept
	hardBreak = "  "
	ellipsis  = "…"
)

var (
	headingRe  = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.*?)(?:\s+#+)?\s*$`)
	bulletRe   = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	orderedRe  = regexp.MustCompile(`^(\s*)(\d+)[.)]\s+(.*)$`)
	taskRe     = regexp.MustCompile(`^\[([ xX])\]\s+(.*)$`)
	quoteRe    = regexp.MustCompile(`^\s{0,3}>\s?(.*)$`)
	alertRe    = regexp.MustCompile(`^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*$`)
	ruleRe     = regexp.MustCompile(`^\s{0,3}(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,})$`)
	fenceRe    = regexp.MustCompile("^\\s*(`{3,}|~{3,})(.*)$")
	langRe     = regexp.MustCompile(`^[A-Za-z0-9_+#.-]{1,` + strconv.Itoa(maxLang) + `}`)
	tableSepRe = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$`)
	// ownFenceRe matches a fence as toTeams writes it: at the start of the
	// line, backticks only, then a language at most.
	ownFenceRe = regexp.MustCompile("^`{3,}[^`]*$")

	linkRe     = regexp.MustCompile(`(!?)\[([^\]\n]*)\]\(\s*<?([^\s<>()]+)>?(?:\s+"[^"\n]*")?\s*\)`)
	autolinkRe = regexp.MustCompile(`<((?:https?://|mailto:)[^\s<>|]+)>`)
	stashRe    = regexp.MustCompile(stashMark + `(\d+)` + stashMark)

	boldItalicRe = regexp.MustCompile(`\*\*\*(\S(?:[^\n]*?\S)?)\*\*\*`)
	boldStarRe   = regexp.MustCompile(`\*\*(\S(?:[^\n]*?\S)?)\*\*`)
	boldUnderRe  = regexp.MustCompile(`(^|[^\w_])__([^\s_](?:[^\n]*?[^\s_])?)__`)
	italicStarRe = regexp.MustCompile(`(^|[^\\*\w])\*([^\s*](?:[^*\n]*?[^\s*])?)\*`)
)

// lineKind is what a converted line is, for deciding where a line break
// must be made explicit.
type lineKind int

const (
	kindBlank lineKind = iota
	kindProse
	kindItem
	kindQuote
	kindBlock // heading, rule, code, table: never continues a paragraph
)

// toTeams prepares Markdown for a Teams message. Teams renders Markdown
// itself, so most of it passes through. What changes:
//
//   - A line break inside a paragraph is made a hard break (two trailing
//     spaces): kōjō writes its messages one fact per line.
//   - Raw HTML is escaped. Teams would otherwise interpret some of it, and
//     the text of a message comes in part from models and repositories.
//   - Images become links, so that opening a message fetches nothing from a
//     server the message chose.
//   - Fences are normalised to backticks, so that a long message can be cut
//     inside a code block and the block reopened.
//   - GitHub alerts (> [!WARNING]) become a bold word in the quote.
//
// Without extended Markdown Teams has no tables, task lists or headings
// below the third level: tables become code blocks, check boxes become
// ☐ and ☑, and the deeper headings become bold lines.
func toTeams(md string, extended bool) string {
	md = strings.NewReplacer("\r\n", "\n", "\r", "\n", stashMark, "", boldMark, "").Replace(md)
	lines := strings.Split(md, "\n")
	out := make([]string, 0, len(lines))
	kinds := make([]lineKind, 0, len(lines))
	add := func(kind lineKind, text ...string) {
		for _, t := range text {
			out = append(out, t)
			kinds = append(kinds, kind)
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		if m := fenceRe.FindStringSubmatch(line); m != nil {
			// Everything up to the closing fence is code, kept verbatim.
			var code []string
			for i++; i < len(lines) && !closesFence(lines[i], m[1]); i++ {
				code = append(code, lines[i])
			}
			f := fenceFor(code)
			add(kindBlock, f+langRe.FindString(strings.TrimSpace(m[2])))
			add(kindBlock, code...)
			add(kindBlock, f)
			continue
		}

		if isTableRow(line) && i+1 < len(lines) && isTableRow(lines[i+1]) && tableSepRe.MatchString(lines[i+1]) {
			var rows []string
			for ; i < len(lines) && isTableRow(lines[i]); i++ {
				rows = append(rows, strings.TrimSpace(lines[i]))
			}
			i--
			if extended {
				for j, row := range rows {
					if j != 1 {
						row = convertInline(row, messageText)
					}
					add(kindBlock, row)
				}
			} else {
				f := fenceFor(rows)
				add(kindBlock, f)
				add(kindBlock, rows...)
				add(kindBlock, f)
			}
			continue
		}

		text, kind := convertLine(line, extended)
		add(kind, text)
	}

	// A paragraph line followed by more of the paragraph ends in a hard
	// break. Where one kind of block follows another without a blank line,
	// one is added: Markdown would otherwise read a line after a list, a
	// quote or a table as part of it, and not every renderer starts a list
	// or a table in the middle of a paragraph.
	joined := make([]string, 0, len(out))
	for i, text := range out {
		if i+1 == len(out) {
			joined = append(joined, text)
			break
		}
		next := out[i+1]
		quoted := func(s string) bool { return strings.TrimSpace(strings.TrimPrefix(s, ">")) != "" }
		var breaks, parts bool
		switch {
		case kinds[i] == kindProse && kinds[i+1] == kindProse:
			breaks = true
		case kinds[i] == kindQuote && kinds[i+1] == kindQuote:
			breaks = quoted(text) && quoted(next)
		case (kinds[i] == kindItem || kinds[i] == kindQuote) && kinds[i+1] == kindProse:
			indented := strings.HasPrefix(next, " ") || strings.HasPrefix(next, "\t")
			breaks, parts = indented, !indented
		case kinds[i] == kindProse && kinds[i+1] == kindItem:
			// Unless the line is the indented continuation of an item.
			parts = !strings.HasPrefix(text, " ") && !strings.HasPrefix(text, "\t")
		case kinds[i] == kindBlock && kinds[i+1] != kindBlock, kinds[i] != kindBlock && kinds[i+1] == kindBlock:
			// Around a heading, a rule, a code block or a table. A blank
			// line that is there already makes this one redundant.
			parts = kinds[i] != kindBlank && kinds[i+1] != kindBlank
		}
		if breaks && !strings.HasSuffix(text, hardBreak) && !strings.HasSuffix(text, `\`) {
			text += hardBreak
		}
		joined = append(joined, text)
		if parts {
			joined = append(joined, "")
		}
	}
	return strings.Join(joined, "\n")
}

// convertLine converts one line of a message that is not inside a code block.
func convertLine(line string, extended bool) (string, lineKind) {
	if strings.TrimSpace(line) == "" {
		return "", kindBlank
	}
	if ruleRe.MatchString(line) {
		return "---", kindBlock
	}
	if m := headingRe.FindStringSubmatch(line); m != nil {
		if !extended && len(m[1]) > 3 {
			// The whole line is bold, so bold inside it would end it early.
			text := strings.TrimSpace(convertInline(strings.NewReplacer("**", "", "__", "").Replace(m[2]), messageText))
			if text == "" {
				return "", kindBlank
			}
			return "**" + text + "**", kindBlock
		}
		return m[1] + " " + convertInline(m[2], messageText), kindBlock
	}
	if m := quoteRe.FindStringSubmatch(line); m != nil {
		if alert := alertRe.FindStringSubmatch(strings.TrimSpace(m[1])); alert != nil {
			return "> **" + alert[1][:1] + strings.ToLower(alert[1][1:]) + "**", kindQuote
		}
		inner, _ := convertLine(m[1], extended)
		return strings.TrimRight("> "+inner, " "), kindQuote
	}
	if m := bulletRe.FindStringSubmatch(line); m != nil {
		item := m[2]
		if t := taskRe.FindStringSubmatch(item); t != nil {
			done := t[1] != " "
			switch {
			case extended && done:
				return m[1] + "- [x] " + convertInline(t[2], messageText), kindItem
			case extended:
				return m[1] + "- [ ] " + convertInline(t[2], messageText), kindItem
			case done:
				return m[1] + "- ☑ " + convertInline(t[2], messageText), kindItem
			default:
				return m[1] + "- ☐ " + convertInline(t[2], messageText), kindItem
			}
		}
		return m[1] + "- " + convertInline(item, messageText), kindItem
	}
	if m := orderedRe.FindStringSubmatch(line); m != nil {
		return m[1] + m[2] + ". " + convertInline(m[3], messageText), kindItem
	}
	return convertInline(line, messageText), kindProse
}

// convertInline converts the inline Markdown of one line with convert,
// leaving code spans untouched.
func convertInline(s string, convert func(string) string) string {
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
			b.WriteString(convert(s[:open+ticks]))
			s = rest
			continue
		}
		b.WriteString(convert(s[:open]))
		b.WriteString(s[open : open+ticks+end+ticks])
		s = rest[end+ticks:]
	}
	b.WriteString(convert(s))
	return b.String()
}

// messageText converts inline Markdown of a message that holds no code
// span: links are kept, images and autolinks become links, and the two
// characters that start HTML are escaped.
func messageText(s string) string {
	return withLinks(s, escapeHTML, func(s string) string { return s })
}

// cardText converts inline Markdown for a TextBlock of an Adaptive Card,
// whose Markdown knows **bold**, _italic_, lists and links, and no HTML.
func cardText(s string) string {
	return withLinks(s, func(s string) string { return s }, func(s string) string {
		s = boldItalicRe.ReplaceAllString(s, boldMark+"_${1}_"+boldMark)
		s = boldStarRe.ReplaceAllString(s, boldMark+"${1}"+boldMark)
		s = boldUnderRe.ReplaceAllString(s, "${1}"+boldMark+"${2}"+boldMark)
		s = italicStarRe.ReplaceAllString(s, "${1}_${2}_")
		return strings.ReplaceAll(s, boldMark, "**")
	})
}

// withLinks rewrites the links of s, applies escape to every piece of text
// (link labels included) and emphasis to the text between the links.
func withLinks(s string, escape, emphasis func(string) string) string {
	if s == "" {
		return ""
	}
	var stash []string
	hold := func(v string) string {
		stash = append(stash, v)
		return stashMark + strconv.Itoa(len(stash)-1) + stashMark
	}
	s = linkRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := linkRe.FindStringSubmatch(m)
		return hold(link(sub[3], sub[2], escape))
	})
	s = autolinkRe.ReplaceAllStringFunc(s, func(m string) string {
		return hold(link(autolinkRe.FindStringSubmatch(m)[1], "", escape))
	})
	s = emphasis(escape(s))
	return stashRe.ReplaceAllStringFunc(s, func(m string) string {
		i, err := strconv.Atoi(strings.Trim(m, stashMark))
		if err != nil || i >= len(stash) {
			return ""
		}
		return stash[i]
	})
}

// link renders a Markdown link. Only absolute targets are links in a chat
// message, so a relative one is written out next to its label.
func link(target, label string, escape func(string) string) string {
	label = strings.TrimSpace(label)
	absolute := strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:")
	if !absolute {
		if label == "" || label == target {
			return escape(target)
		}
		return escape(label) + " (" + escape(target) + ")"
	}
	if label == "" {
		label = strings.TrimPrefix(target, "mailto:")
	}
	// A bracket inside the label would end it early.
	return "[" + escape(strings.NewReplacer("[", "(", "]", ")").Replace(label)) + "](" + target + ")"
}

// escapeHTML escapes the characters that start a tag or an entity.
func escapeHTML(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;").Replace(s)
}

// fenceFor is a backtick fence longer than any run of backticks in the code.
func fenceFor(code []string) string {
	longest := 0
	for _, line := range code {
		for i := 0; i < len(line); {
			if line[i] != '`' {
				i++
				continue
			}
			run := countPrefix(line[i:], '`')
			longest = max(longest, run)
			i += run
		}
	}
	return strings.Repeat("`", min(max(len(fence), longest+1), maxFence))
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

// splitMarkdown cuts the output of toTeams into chunks of at most limit
// units. It cuts between lines, at a blank line when one is near, and inside
// a line only when the line alone is too long. A code block that spans a cut
// is closed at the end of one chunk and reopened, with its language, at the
// start of the next.
func splitMarkdown(s string, limit int) []string {
	s = strings.Trim(s, "\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if units(s) <= limit {
		return []string{s}
	}

	type line struct {
		text string
		code bool // inside a code block, or one of its fences
	}
	var (
		chunks []string
		cur    []line
		size   int    // units of cur joined with newlines
		open   string // the opening fence when the end of cur is inside a code block
	)
	closer := func(open string) string { return strings.Repeat("`", countPrefix(open, '`')) }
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
	emit := func(lines []line, closeWith string) {
		for len(lines) > 0 && strings.TrimSpace(lines[0].text) == "" {
			lines = lines[1:]
		}
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1].text) == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			return
		}
		parts := make([]string, len(lines))
		for i, l := range lines {
			parts[i] = l.text
		}
		text := strings.Join(parts, "\n")
		if closeWith != "" {
			text += "\n" + closeWith
		}
		chunks = append(chunks, text)
	}
	flush := func() {
		if open != "" {
			if len(cur) > 0 && cur[len(cur)-1].text == open {
				// The block was only just opened: it moves to the next chunk.
				emit(cur[:len(cur)-1], "")
			} else {
				emit(cur, closer(open))
			}
			cur, size = []line{{text: open, code: true}}, units(open)
			return
		}
		// Prefer to cut at a blank line in the second half of the chunk.
		for j := len(cur) - 1; j > 0; j-- {
			if cur[j].code || strings.TrimSpace(cur[j].text) != "" {
				continue
			}
			if measure(cur[:j]) < size/2 {
				break
			}
			rest := append([]line(nil), cur[j+1:]...)
			emit(cur[:j], "")
			cur, size = rest, measure(rest)
			return
		}
		emit(cur, "")
		cur, size = nil, 0
	}

	for _, raw := range strings.Split(s, "\n") {
		// Inside a code block a line must fit between the reopened fence
		// and the closing one.
		room := limit
		if open != "" {
			room = max(limit-units(open)-len(closer(open))-2, 1)
		}
		for _, piece := range wrapLine(raw, room) {
			opens := open == "" && ownFenceRe.MatchString(piece)
			closes := open != "" && piece == closer(open)
			for len(cur) > 0 {
				need := size + 1 + units(piece)
				if open != "" && !closes {
					need += 1 + len(closer(open)) // room to close the block after this line
				}
				if need <= limit {
					break
				}
				before := len(cur)
				flush()
				if len(cur) >= before {
					break
				}
			}
			if len(cur) > 0 {
				size++
			}
			cur = append(cur, line{text: piece, code: open != "" || opens})
			size += units(piece)
			switch {
			case opens:
				open = piece
			case closes:
				open = ""
			}
		}
	}
	if open != "" {
		emit(cur, closer(open))
	} else {
		emit(cur, "")
	}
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
