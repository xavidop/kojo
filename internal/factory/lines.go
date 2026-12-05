package factory

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The editor changes a file by whole lines. yaml.v3 re-encoding drops blank
// lines, re-pads comments and re-indents sequences, so the parsed nodes are
// used only to find which lines hold what; every line outside a change is
// copied as it was, byte for byte.

// text is a file split into lines, each with its line ending.
type text struct {
	lines []string
	eol   string
	// noFinalEOL is set when the file did not end with a line ending: one
	// was added to its last line to edit it, and is taken off again.
	noFinalEOL bool
	edits      []splice
}

// splice replaces lines [from, to) with lines (each with its ending). An
// insertion has from == to.
type splice struct {
	from, to int
	lines    []string
	// indent orders insertions at one place: a deeper one goes first,
	// because it ends a nested mapping that ends there too.
	indent int
}

// entry is a mapping key with its value, or a sequence item, by line index
// (0-based).
type entry struct {
	key, value *yaml.Node // key is the item itself for a sequence
	// start is the first line of the comment lines directly above the
	// entry (its key line when there are none).
	start int
	// line is the key's (or the item's "- ") line.
	line int
	// bodyEnd ends the entry's own lines: its end with trailing blank and
	// comment-only lines left out. A replacement or removal touches
	// [line, bodyEnd), so comments directly above an entry stay.
	bodyEnd int
	// end is where the next entry starts, or its parent's end.
	end int
}

func newText(src []byte) *text {
	t := &text{eol: "\n"}
	s := string(src)
	if s == "" {
		return t
	}
	t.lines = strings.SplitAfter(s, "\n")
	if t.lines[len(t.lines)-1] == "" {
		t.lines = t.lines[:len(t.lines)-1]
	}
	if strings.HasSuffix(t.lines[0], "\r\n") {
		t.eol = "\r\n"
	}
	if last := t.lines[len(t.lines)-1]; !strings.HasSuffix(last, "\n") {
		t.lines[len(t.lines)-1] = last + t.eol
		t.noFinalEOL = true
	}
	return t
}

// content is line i without its ending.
func (t *text) content(i int) string {
	return strings.TrimRight(t.lines[i], "\r\n")
}

func (t *text) blank(i int) bool {
	return strings.TrimSpace(t.content(i)) == ""
}

func (t *text) comment(i int) bool {
	return strings.HasPrefix(strings.TrimLeft(t.content(i), " \t"), "#")
}

// indent is the number of leading spaces of line i.
func (t *text) indent(i int) int {
	c := t.content(i)
	return len(c) - len(strings.TrimLeft(c, " "))
}

// entries lists the entries of a block mapping or sequence whose lines end
// at parentEnd.
func (t *text) entries(n *yaml.Node, parentEnd int) []entry {
	var out []entry
	switch n.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			out = append(out, entry{key: n.Content[i], value: n.Content[i+1], line: n.Content[i].Line - 1})
		}
	case yaml.SequenceNode:
		for _, item := range n.Content {
			out = append(out, entry{key: item, value: item, line: item.Line - 1})
		}
	}
	for i := range out {
		s := out[i].line
		for s > 0 && t.comment(s-1) {
			s--
		}
		if i > 0 && s <= out[i-1].line {
			s = out[i-1].line + 1
		}
		out[i].start = s
	}
	for i := range out {
		if i+1 < len(out) {
			out[i].end = out[i+1].start
		} else {
			out[i].end = max(parentEnd, out[i].line+1)
		}
		b := out[i].end
		for b > out[i].line+1 && (t.blank(b-1) || t.comment(b-1)) {
			b--
		}
		out[i].bodyEnd = b
	}
	return out
}

// find returns the entry of mapping key name.
func find(es []entry, name string) (entry, bool) {
	for _, e := range es {
		if e.key.Value == name {
			return e, true
		}
	}
	return entry{}, false
}

// replace records a replacement of lines [from, to).
func (t *text) replace(from, to int, lines []string) {
	t.edits = append(t.edits, splice{from: from, to: to, lines: lines})
}

// insert records lines, indented by indent, to insert before line at.
// Insertions at one place go deepest first, and otherwise in the order they
// were recorded in.
func (t *text) insert(at, indent int, lines []string) {
	t.edits = append(t.edits, splice{from: at, to: at, lines: lines, indent: indent})
}

// bytes applies the recorded edits.
func (t *text) bytes() ([]byte, error) {
	edits := slices.Clone(t.edits)
	slices.SortStableFunc(edits, func(a, b splice) int {
		if a.from != b.from {
			return a.from - b.from
		}
		// An insertion goes before a replacement that starts where it is.
		if d := (a.to - a.from) - (b.to - b.from); d != 0 {
			return d
		}
		return b.indent - a.indent
	})
	var out []string
	at := 0
	for _, e := range edits {
		if e.from < at {
			return nil, errors.New("factory: two changes touch the same lines")
		}
		out = append(out, t.lines[at:e.from]...)
		out = append(out, e.lines...)
		at = e.to
	}
	out = append(out, t.lines[at:]...)
	s := strings.Join(out, "")
	if t.noFinalEOL {
		s = strings.TrimSuffix(s, t.eol)
	}
	return []byte(s), nil
}

// render writes n as YAML lines indented by indent spaces, with the file's
// line ending.
func (t *text) render(n *yaml.Node, indent int) ([]string, error) {
	b, err := MarshalYAML(n)
	if err != nil {
		return nil, err
	}
	pad := strings.Repeat(" ", indent)
	var out []string
	for line := range strings.SplitSeq(strings.TrimSuffix(string(b), "\n"), "\n") {
		if line == "" {
			out = append(out, t.eol)
			continue
		}
		out = append(out, pad+line+t.eol)
	}
	return out, nil
}

// inline writes a scalar or flow node as it reads on one line.
func inline(n *yaml.Node) (string, error) {
	b, err := MarshalYAML(n)
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	if strings.Contains(s, "\n") {
		return "", fmt.Errorf("factory: %q does not fit on one line", s)
	}
	return s, nil
}

// rest is what follows a value that starts at column col (1-based, in
// characters) on line i: the whitespace before a comment and the comment,
// or nothing.
func (t *text) rest(i, col int) string {
	r := []rune(t.content(i))
	if col-1 > len(r) {
		return ""
	}
	var quote rune
	for j := col - 1; j < len(r); j++ {
		c := r[j]
		switch {
		case quote == '"' && c == '\\':
			j++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '#' && j > 0 && (r[j-1] == ' ' || r[j-1] == '\t'):
			k := j
			for k > col-1 && (r[k-1] == ' ' || r[k-1] == '\t') {
				k--
			}
			return string(r[k:])
		}
	}
	return ""
}

// prefix is line i up to column col (1-based, in characters).
func (t *text) prefix(i, col int) string {
	r := []rune(t.content(i))
	return string(r[:min(col-1, len(r))])
}

// root parses src and returns its top-level node, nil for a file that is
// empty or holds only comments.
func root(src []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(src, &doc); err != nil {
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil
	}
	return doc.Content[0], nil
}

// stripComments removes the comments of a node tree, so that rendering it
// does not write them a second time.
func stripComments(n *yaml.Node) {
	n.HeadComment, n.LineComment, n.FootComment = "", "", ""
	for _, c := range n.Content {
		stripComments(c)
	}
}

// pair is a one-key mapping node.
func pair(key string, value *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value,
	}}
}
