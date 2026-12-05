package factory

import (
	"errors"
	"reflect"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
)

// field is one setting of a merge policy that factory.yaml may hold, by its
// path of keys under merge_policy. trigger_permission and inherit are not
// fields: factory.yaml cannot set them.
type field struct {
	path  []string
	value any
}

func policyFields(mp config.MergePolicy) []field {
	return []field{
		{[]string{"mode"}, mp.Mode},
		{[]string{"merge_method"}, mp.MergeMethod},
		{[]string{"approval_timeout"}, mp.ApprovalTimeout},
		{[]string{"risk", "max_changed_lines"}, mp.Risk.MaxChangedLines},
		{[]string{"risk", "sensitive_paths"}, mp.Risk.SensitivePaths},
		{[]string{"risk", "low_below"}, mp.Risk.LowBelow},
		{[]string{"risk", "high_above"}, mp.Risk.HighAbove},
		{[]string{"risk", "classifier"}, mp.Risk.Classifier},
	}
}

// policyChanges lists the fields of want whose value differs from base's.
func policyChanges(base, want config.MergePolicy) []field {
	b, w := policyFields(base), policyFields(want)
	var out []field
	for i := range w {
		if !reflect.DeepEqual(b[i].value, w[i].value) {
			out = append(out, w[i])
		}
	}
	return out
}

// shortDuration writes d as people do: 45m, 2h, 1h30m, not 45m0s.
func shortDuration(d config.Duration) string {
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// valueNode is v as a YAML node; a duration is written short.
func valueNode(v any) (*yaml.Node, error) {
	if d, ok := v.(config.Duration); ok {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: shortDuration(d)}, nil
	}
	var n yaml.Node
	if err := n.Encode(v); err != nil {
		return nil, err
	}
	return &n, nil
}

// mappingOf builds a block mapping from fields whose paths are relative to
// it.
func mappingOf(fields []field) (*yaml.Node, error) {
	m := &yaml.Node{Kind: yaml.MappingNode}
	for _, f := range fields {
		if err := setPath(m, f.path, f.value); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// setPath sets the value at path in mapping m, adding keys and mappings
// that are missing.
func setPath(m *yaml.Node, path []string, v any) error {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != path[0] {
			continue
		}
		if len(path) == 1 {
			n, err := valueNode(v)
			if err != nil {
				return err
			}
			m.Content[i+1] = n
			return nil
		}
		if m.Content[i+1].Kind != yaml.MappingNode {
			m.Content[i+1] = &yaml.Node{Kind: yaml.MappingNode}
		}
		return setPath(m.Content[i+1], path[1:], v)
	}
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: path[0]}
	if len(path) == 1 {
		n, err := valueNode(v)
		if err != nil {
			return err
		}
		m.Content = append(m.Content, key, n)
		return nil
	}
	sub := &yaml.Node{Kind: yaml.MappingNode}
	m.Content = append(m.Content, key, sub)
	return setPath(sub, path[1:], v)
}

// groups splits fields by their first key, in order, with paths made
// relative to that key.
func groups(fields []field) (heads []string, by map[string][]field) {
	by = map[string][]field{}
	for _, f := range fields {
		h := f.path[0]
		if _, ok := by[h]; !ok {
			heads = append(heads, h)
		}
		by[h] = append(by[h], f)
	}
	return heads, by
}

func implicitNull(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && n.Tag == "!!null" && (n.Value == "" || n.Value == "~" || strings.EqualFold(n.Value, "null"))
}

// editMapping writes fields into the mapping that is e's value.
func (t *text) editMapping(e entry, fields []field) error {
	if len(fields) == 0 {
		return nil
	}
	if e.value.Style&yaml.FlowStyle != 0 {
		return t.rewriteFlow(e, fields)
	}
	es := t.entries(e.value, e.bodyEnd)
	if len(es) == 0 {
		return errors.New("factory: an empty block mapping")
	}
	indent := es[0].key.Column - 1
	end := es[len(es)-1].bodyEnd
	heads, by := groups(fields)
	for _, h := range heads {
		fs := by[h]
		child, found := find(es, h)
		if len(fs[0].path) > 1 {
			rel := make([]field, len(fs))
			for i, f := range fs {
				rel[i] = field{path: f.path[1:], value: f.value}
			}
			switch {
			case found && child.value.Kind == yaml.MappingNode:
				if err := t.editMapping(child, rel); err != nil {
					return err
				}
			default:
				m, err := mappingOf(rel)
				if err != nil {
					return err
				}
				if err := t.put(child, found, h, m, indent, end); err != nil {
					return err
				}
			}
			continue
		}
		v, err := valueNode(fs[0].value)
		if err != nil {
			return err
		}
		if err := t.put(child, found, h, v, indent, end); err != nil {
			return err
		}
	}
	return nil
}

// put sets key's value to v: in place when the entry exists, else as a new
// entry at the end of its mapping (line end, indented by indent).
func (t *text) put(child entry, found bool, key string, v *yaml.Node, indent, end int) error {
	if !found {
		lines, err := t.render(pair(key, v), indent)
		if err != nil {
			return err
		}
		t.insert(end, indent, lines)
		return nil
	}
	old := child.value
	if child.bodyEnd == child.line+1 && old.Line == child.key.Line && old.Kind == yaml.ScalarNode &&
		old.Style&(yaml.LiteralStyle|yaml.FoldedStyle) == 0 && !implicitNull(old) && v.Kind == yaml.ScalarNode {
		s, err := inline(v)
		if err != nil {
			return err
		}
		line := t.prefix(child.line, old.Column) + s + t.rest(child.line, old.Column) + t.eol
		t.replace(child.line, child.line+1, []string{line})
		return nil
	}
	lines, err := t.render(pair(key, v), child.key.Column-1)
	if err != nil {
		return err
	}
	t.replace(child.line, child.bodyEnd, lines)
	return nil
}

// rewriteFlow changes a flow mapping (`key: {a: 1}`) in its node tree and
// writes the entry again, on its line when it had one, keeping the comment
// that follows it.
func (t *text) rewriteFlow(e entry, fields []field) error {
	v := e.value
	for _, f := range fields {
		if err := setPath(v, f.path, f.value); err != nil {
			return err
		}
	}
	stripComments(v)
	if v.Line == e.key.Line && e.bodyEnd == e.line+1 {
		s, err := inline(v)
		if err != nil {
			return err
		}
		line := t.prefix(e.line, v.Column) + s + t.rest(e.line, v.Column) + t.eol
		t.replace(e.line, e.line+1, []string{line})
		return nil
	}
	lines, err := t.render(pair(e.key.Value, v), e.key.Column-1)
	if err != nil {
		return err
	}
	t.replace(e.line, e.bodyEnd, lines)
	return nil
}

// topLevel parses a .factory file whose top level is a block mapping (or
// nothing) and lists its entries.
func topLevel(t *text, src []byte, file string) (*yaml.Node, []entry, error) {
	r, err := root(src)
	if err != nil {
		return nil, nil, err
	}
	if r == nil {
		return nil, nil, nil
	}
	if r.Kind != yaml.MappingNode || r.Style&yaml.FlowStyle != 0 {
		return r, nil, errors.New("factory: " + file + " is not a block mapping kōjō can edit")
	}
	return r, t.entries(r, len(t.lines)), nil
}

// EditMergePolicy writes the fields of want that differ from base into the
// merge_policy mapping of a factory.yaml, src. base is the policy src makes
// (skills.SyncedMergePolicy of it), want the normalised proposal. Only the
// keys that change are touched: every other key, comment and blank line
// stays as it was, so the defaults kōjō applies are not frozen into the
// file. trigger_permission and inherit are never written.
func EditMergePolicy(src []byte, base, want config.MergePolicy) ([]byte, error) {
	t := newText(src)
	_, es, err := topLevel(t, src, "factory.yaml")
	if err != nil {
		return nil, err
	}
	e, ok := find(es, "merge_policy")
	if !ok || e.value.Kind != yaml.MappingNode {
		return nil, errors.New("factory: factory.yaml has no merge_policy mapping")
	}
	if err := t.editMapping(e, policyChanges(base, want)); err != nil {
		return nil, err
	}
	return t.bytes()
}

// RemoveMergePolicy takes the merge_policy entry out of a factory.yaml.
// Comment lines above it stay.
func RemoveMergePolicy(src []byte) ([]byte, error) {
	t := newText(src)
	_, es, err := topLevel(t, src, "factory.yaml")
	if err != nil {
		return nil, err
	}
	e, ok := find(es, "merge_policy")
	if !ok {
		return src, nil
	}
	t.replace(e.line, e.bodyEnd, nil)
	return t.bytes()
}

// policyNode is mp as factory.yaml holds it: without trigger_permission and
// inherit, a duration written short.
func policyNode(mp config.MergePolicy) (*yaml.Node, error) {
	mp.TriggerPermission, mp.Inherit = "", false
	var n yaml.Node
	if err := n.Encode(mp); err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "approval_timeout" {
			n.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: shortDuration(mp.ApprovalTimeout)}
		}
	}
	return &n, nil
}

// AddMergePolicy gives a factory.yaml that has no merge policy one: src is
// empty, comments only, `{}`, or a merge_policy key with no value.
func AddMergePolicy(src []byte, mp config.MergePolicy) ([]byte, error) {
	v, err := policyNode(mp)
	if err != nil {
		return nil, err
	}
	t := newText(src)
	r, err := root(src)
	if err != nil {
		return nil, err
	}
	switch {
	case r == nil:
		lines, err := t.render(pair("merge_policy", v), 0)
		if err != nil {
			return nil, err
		}
		t.insert(len(t.lines), 0, lines)
	case r.Kind == yaml.MappingNode && r.Style&yaml.FlowStyle != 0 && len(r.Content) == 0 && r.Line > 0:
		lines, err := t.render(pair("merge_policy", v), 0)
		if err != nil {
			return nil, err
		}
		t.replace(r.Line-1, r.Line, lines)
	case r.Kind == yaml.MappingNode && r.Style&yaml.FlowStyle == 0:
		es := t.entries(r, len(t.lines))
		e, ok := find(es, "merge_policy")
		switch {
		case ok && implicitNull(e.value):
			lines, err := t.render(pair("merge_policy", v), e.key.Column-1)
			if err != nil {
				return nil, err
			}
			t.replace(e.line, e.bodyEnd, lines)
		case ok:
			return nil, errors.New("factory: factory.yaml already has a merge_policy")
		default:
			indent := es[0].key.Column - 1
			lines, err := t.render(pair("merge_policy", v), indent)
			if err != nil {
				return nil, err
			}
			t.insert(es[len(es)-1].bodyEnd, indent, lines)
		}
	default:
		return nil, errors.New("factory: factory.yaml is not a mapping kōjō can add to")
	}
	return t.bytes()
}

// sameSchedule compares two schedules, an empty repos list and none being
// the same.
func sameSchedule(a, b config.Schedule) bool {
	if len(a.Repos) == 0 {
		a.Repos = nil
	}
	if len(b.Repos) == 0 {
		b.Repos = nil
	}
	return reflect.DeepEqual(a, b)
}

func scheduleList(items []config.Schedule) (*yaml.Node, error) {
	if len(items) == 0 {
		return &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle}, nil
	}
	var n yaml.Node
	if err := n.Encode(items); err != nil {
		return nil, err
	}
	return &n, nil
}

// EditSchedules makes a schedules.yaml, src, hold want. src is a bare list
// or a document with a schedules key, and keeps its form. A schedule that
// did not change keeps its lines, comments included; a changed one keeps
// the comment lines directly above it and is written again; new ones are
// written plainly; all in want's order.
func EditSchedules(src []byte, want config.Schedules) ([]byte, error) {
	t := newText(src)
	r, err := root(src)
	if err != nil {
		return nil, err
	}
	items := want.Schedules
	var (
		seq       *yaml.Node
		container entry
		docForm   bool
	)
	switch {
	case r == nil:
		if len(items) == 0 {
			return src, nil
		}
		list, err := scheduleList(items)
		if err != nil {
			return nil, err
		}
		lines, err := t.render(pair("schedules", list), 0)
		if err != nil {
			return nil, err
		}
		t.insert(len(t.lines), 0, lines)
		return t.bytes()
	case r.Kind == yaml.SequenceNode:
		seq = r
	case r.Kind == yaml.MappingNode && r.Style&yaml.FlowStyle == 0:
		e, ok := find(t.entries(r, len(t.lines)), "schedules")
		if !ok {
			return nil, errors.New("factory: schedules.yaml has no schedules key")
		}
		container, docForm, seq = e, true, e.value
	default:
		return nil, errors.New("factory: schedules.yaml is not a list or a mapping kōjō can edit")
	}

	whole := seq.Kind != yaml.SequenceNode || seq.Style&yaml.FlowStyle != 0 || len(seq.Content) == 0 || len(items) == 0
	if whole {
		list, err := scheduleList(items)
		if err != nil {
			return nil, err
		}
		if docForm {
			lines, err := t.render(pair("schedules", list), container.key.Column-1)
			if err != nil {
				return nil, err
			}
			t.replace(container.line, container.bodyEnd, lines)
			return t.bytes()
		}
		lines, err := t.render(list, 0)
		if err != nil {
			return nil, err
		}
		from, to := seq.Line-1, len(t.lines)
		if seq.Style&yaml.FlowStyle == 0 && len(seq.Content) > 0 {
			es := t.entries(seq, len(t.lines))
			from, to = es[0].line, es[len(es)-1].bodyEnd
		} else {
			for to > from+1 && (t.blank(to-1) || t.comment(to-1)) {
				to--
			}
		}
		t.replace(from, to, lines)
		return t.bytes()
	}

	parentEnd := len(t.lines)
	if docForm {
		parentEnd = container.bodyEnd
	}
	es := t.entries(seq, parentEnd)
	olds := make([]config.Schedule, len(es))
	for i, e := range es {
		if err := e.value.Decode(&olds[i]); err != nil {
			return nil, err
		}
	}
	dash := t.indent(es[0].line)
	last := len(es) - 1
	// chunk is an item's own lines: the comments directly above it (not for
	// the first item, whose comments read as the list's), its body, and the
	// blank and comment lines after it up to the next item.
	chunk := func(i int) []string {
		from, to := es[i].start, es[i].end
		if i == 0 {
			from = es[i].line
		}
		if i == last {
			to = es[i].bodyEnd
		}
		return t.lines[from:to]
	}
	used := make([]bool, len(es))
	var out []string
	for _, w := range items {
		j := -1
		for i := range olds {
			if !used[i] && sameSchedule(olds[i], w) {
				j = i
				break
			}
		}
		if j >= 0 {
			used[j] = true
			out = append(out, chunk(j)...)
			continue
		}
		var lines []string
		for i := range olds {
			if !used[i] && olds[i].Name == w.Name {
				used[i] = true
				if i > 0 {
					lines = append(lines, t.lines[es[i].start:es[i].line]...)
				}
				j = i
				break
			}
		}
		item, err := scheduleList([]config.Schedule{w})
		if err != nil {
			return nil, err
		}
		body, err := t.render(item, dash)
		if err != nil {
			return nil, err
		}
		lines = append(lines, body...)
		if j >= 0 && j != last {
			lines = append(lines, t.lines[es[j].bodyEnd:es[j].end]...)
		}
		out = append(out, lines...)
	}
	t.replace(es[0].line, es[last].bodyEnd, out)
	return t.bytes()
}
