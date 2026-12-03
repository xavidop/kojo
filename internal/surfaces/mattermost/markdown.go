package mattermost

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxPostRunes is the longest message a Mattermost server is sure to
	// take: 16383 characters. Servers report their own limit as MaxPostSize
	// and newer ones allow more, never less.
	maxPostRunes = 16383
	// maxAttachmentRunes bounds the text of an approval. Mattermost folds a
	// long attachment behind "Show more"; past this it is cut.
	maxAttachmentRunes = 8000
	maxTitleRunes      = 250
	maxButtonRunes     = 80
	// maxOptions bounds the buttons of one approval, so that they stay
	// usable; Mattermost itself documents no limit.
	maxOptions = 20

	ellipsis = "…"
	// zeroWidthSpace between "@" and a name keeps Mattermost from reading
	// the two as a mention. It does not show.
	zeroWidthSpace = "\u200b"
)

// toMattermost prepares Markdown for a Mattermost post. Mattermost renders
// Markdown itself, so the text stays as it is, with one exception: an
// @mention outside code is defused. What kōjō posts is largely written by a
// model that has read untrusted text, and a post must not be able to notify
// @channel, or a person who happens to share a name with a forge account.
func toMattermost(md string) string {
	md = strings.ReplaceAll(md, "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(md) + 16)
	for _, seg := range segments(md) {
		if seg.code {
			b.WriteString(seg.text)
			continue
		}
		b.WriteString(defuseMentions(seg.text))
	}
	return strings.Trim(b.String(), "\n")
}

// defuseMentions puts a zero-width space after every "@" that starts a
// mention.
func defuseMentions(s string) string {
	if !strings.Contains(s, "@") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	prev := rune(-1)
	for i, r := range s {
		b.WriteRune(r)
		if r == '@' && !isMentionRune(prev) {
			if next, _ := utf8.DecodeRuneInString(s[i+1:]); isNameRune(next) {
				b.WriteString(zeroWidthSpace)
			}
		}
		prev = r
	}
	return b.String()
}

// isNameRune reports whether r can be part of a username or a mention
// keyword such as channel.
func isNameRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// isMentionRune reports whether r glues to what follows it: Mattermost
// reads "a@b" and "a.@b" as one word, not as a mention of b.
func isMentionRune(r rune) bool {
	return isNameRune(r) || r == '.' || r == '@' || r == ':'
}

// segment is a stretch of Markdown that is either code (a fenced block or
// an inline span, delimiters included) or not. The segments of a text, put
// together, are the text.
type segment struct {
	text string
	code bool
}

// segments splits Markdown into code and everything else.
func segments(md string) []segment {
	var (
		out   []segment
		prose strings.Builder // lines outside fenced blocks, not yet split
		block strings.Builder // the fenced block being read
		open  fenceMark
	)
	flushProse := func() {
		if prose.Len() > 0 {
			out = append(out, inlineSegments(prose.String())...)
			prose.Reset()
		}
	}
	for len(md) > 0 {
		line := md
		if i := strings.IndexByte(md, '\n'); i >= 0 {
			line = md[:i+1]
		}
		md = md[len(line):]

		switch mark, isFence := parseFence(line); {
		case open.n == 0 && isFence:
			flushProse()
			open = mark
			block.WriteString(line)
		case open.n == 0:
			prose.WriteString(line)
		default:
			block.WriteString(line)
			if isFence && mark.closes(open) {
				out = append(out, segment{text: block.String(), code: true})
				block.Reset()
				open = fenceMark{}
			}
		}
	}
	flushProse()
	if block.Len() > 0 {
		// A block that is never closed runs to the end of the text.
		out = append(out, segment{text: block.String(), code: true})
	}
	return out
}

// inlineSegments splits text without fenced blocks at its inline code spans.
func inlineSegments(s string) []segment {
	var out []segment
	start := 0 // start of the text not yet emitted
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		n := countRun(s[i:], '`')
		end := closingRun(s[i+n:], n)
		if end < 0 {
			i += n // a lone run of backticks is text
			continue
		}
		if i > start {
			out = append(out, segment{text: s[start:i]})
		}
		stop := i + n + end + n
		out = append(out, segment{text: s[i:stop], code: true})
		start, i = stop, stop
	}
	if start < len(s) {
		out = append(out, segment{text: s[start:]})
	}
	return out
}

// countRun counts the bytes c that s starts with.
func countRun(s string, c byte) int {
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return n
}

// closingRun returns the offset in s of the next run of exactly n
// backticks, or -1.
func closingRun(s string, n int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := countRun(s[i:], '`')
		if run == n {
			return i
		}
		i += run
	}
	return -1
}

// fenceMark is the delimiter of a fenced code block: three or more
// backticks or tildes.
type fenceMark struct {
	char byte
	n    int
	bare bool // nothing follows the delimiter on its line
}

// closes reports whether m ends a block that open started.
func (m fenceMark) closes(open fenceMark) bool {
	return m.bare && m.char == open.char && m.n >= open.n
}

// parseFence reads a line as the delimiter of a fenced code block.
func parseFence(line string) (fenceMark, bool) {
	line = strings.TrimRight(line, "\r\n")
	indent := countRun(line, ' ')
	if indent > 3 || indent == len(line) {
		return fenceMark{}, false
	}
	line = line[indent:]
	c := line[0]
	if c != '`' && c != '~' {
		return fenceMark{}, false
	}
	n := countRun(line, c)
	if n < 3 {
		return fenceMark{}, false
	}
	rest := strings.TrimSpace(line[n:])
	if c == '`' && strings.Contains(rest, "`") {
		return fenceMark{}, false // inline code, not a fence
	}
	return fenceMark{char: c, n: n, bare: rest == ""}, true
}

// truncate cuts s to at most limit characters, ending in an ellipsis when
// something was cut.
func truncate(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return strings.TrimRightFunc(cutRunes(s, limit-1), unicode.IsSpace) + ellipsis
}

// cutRunes returns the first n characters of s.
func cutRunes(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// splitMarkdown cuts Markdown into pieces of at most limit characters. It
// cuts between lines, preferably at a blank line, and a fenced code block
// that is cut is closed in one piece and opened again in the next. A single
// line longer than a piece is cut at a space when there is one.
func splitMarkdown(s string, limit int) []string {
	s = strings.Trim(s, "\n")
	if strings.TrimSpace(s) == "" {
		return nil
	}
	if utf8.RuneCountInString(s) <= limit {
		return []string{s}
	}

	type line struct {
		text  string
		runes int
		blank bool // a blank line outside code: a good place to cut
	}
	var (
		pieces []string
		cur    []line
		size   int       // characters of cur joined with newlines
		open   fenceMark // the fenced block the end of cur is inside of
		opener string    // the line that opened it
	)
	closing := func() string { return strings.Repeat(string(open.char), open.n) }
	// room is what a piece may hold besides the line that closes a block.
	room := func() int {
		if open.n == 0 {
			return limit
		}
		return limit - open.n - 1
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
		if closeWith != "" && len(lines) == 1 && lines[0].text == opener {
			return // only the opening line: the block moves to the next piece whole
		}
		parts := make([]string, 0, len(lines)+1)
		for _, l := range lines {
			parts = append(parts, l.text)
		}
		if closeWith != "" {
			parts = append(parts, closeWith)
		}
		pieces = append(pieces, strings.Join(parts, "\n"))
	}
	measure := func(lines []line) int {
		n := 0
		for i, l := range lines {
			if i > 0 {
				n++
			}
			n += l.runes
		}
		return n
	}
	flush := func() {
		if open.n == 0 {
			// Prefer the last blank line in the second half of the piece.
			for j := len(cur) - 1; j > 0; j-- {
				if !cur[j].blank {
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
			return
		}
		emit(cur, closing())
		cur = []line{{text: opener, runes: utf8.RuneCountInString(opener)}}
		size = cur[0].runes
	}
	add := func(text string, blank bool) {
		n := utf8.RuneCountInString(text)
		for len(cur) > 0 && size+1+n > room() {
			before := len(cur)
			flush()
			if len(cur) >= before {
				break // nothing more can be moved out of the piece
			}
		}
		if len(cur) > 0 {
			size++
		}
		cur = append(cur, line{text: text, runes: n, blank: blank})
		size += n
	}

	for _, text := range strings.Split(s, "\n") {
		mark, isFence := parseFence(text)
		switch {
		case open.n == 0 && isFence:
			// The opening line, a line of code and the closing line must
			// fit in what is left of the piece.
			if len(cur) > 0 && size+1+utf8.RuneCountInString(text)+limit/8 > limit {
				flush()
			}
			add(text, false)
			open, opener = mark, text
			continue
		case open.n > 0 && isFence && mark.closes(open):
			// Room is reserved for a closing line as long as the opening
			// delimiter. A longer one is written in that form.
			if size+1+utf8.RuneCountInString(text) > limit {
				text = closing()
			}
			cur = append(cur, line{text: text, runes: utf8.RuneCountInString(text)})
			size += 1 + utf8.RuneCountInString(text)
			open, opener = fenceMark{}, ""
			continue
		}
		// A line too long for a piece of its own is cut.
		longest := max(room()-utf8.RuneCountInString(opener)-1, 1)
		for utf8.RuneCountInString(text) > longest {
			if open.n > 0 {
				// Code is cut where the room ends, without touching spaces.
				head := cutRunes(text, longest)
				add(head, false)
				text = text[len(head):]
				continue
			}
			head := cutLine(text, longest)
			add(head, false)
			text = strings.TrimLeft(text[len(head):], " ")
		}
		add(text, open.n == 0 && strings.TrimSpace(text) == "")
	}
	if open.n > 0 {
		emit(cur, closing()) // the text ended inside a block
	} else {
		emit(cur, "")
	}
	return pieces
}

// cutLine returns the start of s, at most limit characters long, ending at
// a space when one is found in its second half.
func cutLine(s string, limit int) string {
	head := cutRunes(s, limit)
	if i := strings.LastIndexByte(head, ' '); i > len(head)/2 {
		return head[:i]
	}
	return head
}
