package report

import (
	"html"
	"html/template"
	"regexp"
	"strings"
)

var (
	heading  = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	bullet   = regexp.MustCompile(`^(\s*)[-*+]\s+(.*)$`)
	numbered = regexp.MustCompile(`^(\s*)\d{1,9}[.)]\s+(.*)$`)
	bold     = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
)

// markdown renders the Markdown kōjō writes (a session's summary, the goal
// critic's report) for the report page. Every character of the input is
// HTML-escaped and only the structure is kept: headings, paragraphs, lists,
// quotes, fenced code, inline code and bold. A link is left as the text
// that was written, never made a link, and raw HTML is shown as text, so
// nothing a model wrote can run or send a reader elsewhere.
func markdown(src string) template.HTML {
	var b strings.Builder
	var para []string
	list := "" // "ul" or "ol" while a list is open
	code := false
	flush := func() {
		if len(para) > 0 {
			b.WriteString("<p>" + strings.Join(para, "<br>") + "</p>\n")
			para = nil
		}
	}
	closeList := func() {
		if list != "" {
			b.WriteString("</" + list + ">\n")
			list = ""
		}
	}
	item := func(kind, indent, text string) {
		flush()
		if list != kind {
			closeList()
			b.WriteString("<" + kind + ">\n")
			list = kind
		}
		class := ""
		if len(indent) >= 2 {
			class = ` class="sub"`
		}
		b.WriteString("<li" + class + ">" + inline(text) + "</li>\n")
	}
	for _, line := range strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if code {
				b.WriteString("</code></pre>\n")
			} else {
				flush()
				closeList()
				b.WriteString("<pre><code>")
			}
			code = !code
			continue
		}
		if code {
			b.WriteString(html.EscapeString(line) + "\n")
			continue
		}
		if m := heading.FindStringSubmatch(trimmed); m != nil {
			flush()
			closeList()
			tag := "h4"
			if len(m[1]) == 1 {
				tag = "h3"
			}
			b.WriteString("<" + tag + ">" + inline(m[2]) + "</" + tag + ">\n")
			continue
		}
		if m := bullet.FindStringSubmatch(line); m != nil {
			item("ul", m[1], m[2])
			continue
		}
		if m := numbered.FindStringSubmatch(line); m != nil {
			item("ol", m[1], m[2])
			continue
		}
		if trimmed == "" {
			flush()
			closeList()
			continue
		}
		if strings.HasPrefix(trimmed, ">") {
			flush()
			closeList()
			b.WriteString("<blockquote>" + inline(strings.TrimSpace(strings.TrimPrefix(trimmed, ">"))) + "</blockquote>\n")
			continue
		}
		closeList()
		para = append(para, inline(trimmed))
	}
	if code {
		b.WriteString("</code></pre>\n")
	}
	flush()
	closeList()
	// The input was escaped piece by piece above; only tags written here
	// are markup.
	return template.HTML(b.String()) //nolint:gosec // every piece of input is escaped by inline or html.EscapeString
}

// inline escapes one line and marks its code spans and bold text.
func inline(s string) string {
	var b strings.Builder
	for {
		start := strings.IndexByte(s, '`')
		if start < 0 {
			break
		}
		end := strings.IndexByte(s[start+1:], '`')
		if end < 0 {
			break
		}
		b.WriteString(emphasis(s[:start]))
		b.WriteString("<code>" + html.EscapeString(s[start+1:start+1+end]) + "</code>")
		s = s[start+1+end+1:]
	}
	b.WriteString(emphasis(s))
	return b.String()
}

// emphasis escapes s and turns **text** into bold. The escaped text has no
// tag of its own, so the only markup is the strong element.
func emphasis(s string) string {
	return bold.ReplaceAllString(html.EscapeString(s), "<strong>$1</strong>")
}
