package jira

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Atlassian Document Format (ADF) is what Jira Cloud's REST API v3 uses for
// descriptions and comment bodies:
// https://developer.atlassian.com/cloud/jira/platform/apis/document/structure/.

// node is one ADF node.
type node struct {
	Type    string         `json:"type"`
	Text    string         `json:"text,omitempty"`
	Attrs   map[string]any `json:"attrs,omitempty"`
	Marks   []mark         `json:"marks,omitempty"`
	Content []node         `json:"content,omitempty"`
	Version int            `json:"version,omitempty"`
}

type mark struct {
	Type  string         `json:"type"`
	Attrs map[string]any `json:"attrs,omitempty"`
}

// richText is a field that is ADF in REST v3 and may be a plain string
// (wiki markup) in a webhook, which the documentation does not settle.
type richText struct {
	Doc  *node
	Text string
}

func (r *richText) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &r.Text)
	}
	if string(b) == "null" {
		return nil
	}
	r.Doc = &node{}
	return json.Unmarshal(b, r.Doc)
}

// String is the field as plain text.
func (r richText) String() string {
	if r.Doc != nil {
		return adfText(r.Doc)
	}
	return r.Text
}

// mentions reports whether the field mentions an account: an ADF mention
// node, or wiki markup's [~accountid:<id>].
func (r richText) mentions(accountID string) bool {
	if accountID == "" {
		return false
	}
	if r.Doc != nil {
		return adfMentions(r.Doc, accountID)
	}
	return strings.Contains(strings.ToLower(r.Text), "[~accountid:"+strings.ToLower(accountID)+"]")
}

func adfMentions(n *node, accountID string) bool {
	if n.Type == "mention" {
		if id, _ := n.Attrs["id"].(string); id == accountID {
			return true
		}
	}
	for i := range n.Content {
		if adfMentions(&n.Content[i], accountID) {
			return true
		}
	}
	return false
}

// adfText renders an ADF document as plain text, close to Markdown.
func adfText(n *node) string {
	var b strings.Builder
	writeText(&b, n, "")
	return strings.TrimSpace(blankLinesRE.ReplaceAllString(b.String(), "\n\n"))
}

func writeText(b *strings.Builder, n *node, indent string) {
	switch n.Type {
	case "text":
		b.WriteString(n.Text)
		for _, m := range n.Marks {
			if href, _ := m.Attrs["href"].(string); m.Type == "link" && href != "" && href != n.Text {
				b.WriteString(" (" + href + ")")
			}
		}
		return
	case "hardBreak":
		b.WriteString("\n" + indent)
		return
	case "mention", "emoji":
		t, _ := n.Attrs["text"].(string)
		b.WriteString(t)
		return
	case "inlineCard", "blockCard", "embedCard":
		u, _ := n.Attrs["url"].(string)
		b.WriteString(u)
		return
	case "codeBlock":
		b.WriteString("```\n")
		for i := range n.Content {
			writeText(b, &n.Content[i], "")
		}
		b.WriteString("\n```\n\n")
		return
	case "listItem":
		b.WriteString(indent + "- ")
		for i := range n.Content {
			writeText(b, &n.Content[i], indent+"  ")
		}
		return
	case "bulletList", "orderedList":
		for i := range n.Content {
			writeText(b, &n.Content[i], indent)
		}
		b.WriteString("\n")
		return
	case "rule":
		b.WriteString("---\n\n")
		return
	}
	for i := range n.Content {
		writeText(b, &n.Content[i], indent)
	}
	switch n.Type {
	case "paragraph", "heading", "blockquote", "panel", "table", "tableRow":
		if indent != "" {
			b.WriteString("\n")
		} else {
			b.WriteString("\n\n")
		}
	case "tableCell", "tableHeader":
		b.WriteString(" | ")
	}
}

// blankLinesRE is a run of blank lines.
var blankLinesRE = regexp.MustCompile(`\n{3,}`)

// inlineRE finds what becomes a mark in a paragraph: a Markdown link, a
// bare URL, inline code and bold text.
var inlineRE = regexp.MustCompile("\\[([^\\]\\n]+)\\]\\((https?://[^)\\s]+)\\)|(https?://[^\\s<>()]+)|`([^`\\n]+)`|\\*\\*([^*\\n]+)\\*\\*")

// toADF turns the Markdown kōjō writes into an ADF document: paragraphs
// with line breaks, bullet lists, code blocks, and links, code and bold
// inside a paragraph. Anything else stays as text.
func toADF(md string) node {
	doc := node{Type: "doc", Version: 1}
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	var para []string
	var list []node
	flushPara := func() {
		if len(para) > 0 {
			doc.Content = append(doc.Content, node{Type: "paragraph", Content: inlines(strings.Join(para, "\n"))})
			para = nil
		}
	}
	flushList := func() {
		if len(list) > 0 {
			doc.Content = append(doc.Content, node{Type: "bulletList", Content: list})
			list = nil
		}
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			flushPara()
			flushList()
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			cb := node{Type: "codeBlock"}
			if c := strings.Join(code, "\n"); c != "" {
				cb.Content = []node{{Type: "text", Text: c}}
			}
			doc.Content = append(doc.Content, cb)
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "• "):
			flushPara()
			item := strings.TrimSpace(strings.TrimLeft(trimmed, "-*• "))
			list = append(list, node{Type: "listItem", Content: []node{{Type: "paragraph", Content: inlines(item)}}})
		case trimmed == "":
			flushPara()
			flushList()
		default:
			flushList()
			para = append(para, line)
		}
	}
	flushPara()
	flushList()
	if len(doc.Content) == 0 {
		doc.Content = []node{{Type: "paragraph"}}
	}
	return doc
}

// inlines is the content of one paragraph.
func inlines(s string) []node {
	var out []node
	text := func(t string, marks ...mark) {
		for i, part := range strings.Split(t, "\n") {
			if i > 0 {
				out = append(out, node{Type: "hardBreak"})
			}
			if part != "" {
				out = append(out, node{Type: "text", Text: part, Marks: marks})
			}
		}
	}
	rest := s
	for {
		loc := inlineRE.FindStringSubmatchIndex(rest)
		if loc == nil {
			text(rest)
			return out
		}
		text(rest[:loc[0]])
		group := func(i int) string {
			if loc[2*i] < 0 {
				return ""
			}
			return rest[loc[2*i]:loc[2*i+1]]
		}
		switch {
		case group(1) != "":
			text(group(1), mark{Type: "link", Attrs: map[string]any{"href": group(2)}})
		case group(3) != "":
			u := strings.TrimRight(group(3), ".,;:")
			text(u, mark{Type: "link", Attrs: map[string]any{"href": u}})
			if tail := group(3)[len(u):]; tail != "" {
				text(tail)
			}
		case group(4) != "":
			text(group(4), mark{Type: "code"})
		case group(5) != "":
			text(group(5), mark{Type: "strong"})
		}
		rest = rest[loc[1]:]
	}
}
