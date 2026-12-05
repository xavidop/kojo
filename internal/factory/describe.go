package factory

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/config"
)

// flowText writes v on one line: a list as [a, b], a duration short.
func flowText(v any) string {
	n, err := valueNode(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if n.Kind == yaml.SequenceNode || n.Kind == yaml.MappingNode {
		n.Style = yaml.FlowStyle
	}
	s, err := inline(n)
	if err != nil {
		return fmt.Sprint(v)
	}
	return s
}

// DescribeMergePolicy is the change from before to after as the lines of a
// diff block: one -/+ pair per field that differs, risk fields as
// risk.<name>, in the order of config.MergePolicy. trigger_permission and
// inherit are left out, as factory.yaml cannot hold them.
func DescribeMergePolicy(before, after config.MergePolicy) string {
	var b strings.Builder
	bf, af := policyFields(before), policyFields(after)
	for i := range af {
		if reflect.DeepEqual(bf[i].value, af[i].value) {
			continue
		}
		name := strings.Join(af[i].path, ".")
		fmt.Fprintf(&b, "-%s: %s\n+%s: %s\n", name, flowText(bf[i].value), name, flowText(af[i].value))
	}
	return b.String()
}

// scheduleLines writes one schedule as a one-item list, each line prefixed
// with sign.
func scheduleLines(b *strings.Builder, s config.Schedule, sign string) {
	out, err := MarshalYAML([]config.Schedule{s})
	if err != nil {
		fmt.Fprintf(b, "%s- name: %s\n", sign, s.Name)
		return
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		b.WriteString(sign + line + "\n")
	}
}

// DescribeSchedules is the change from before to after as the lines of a
// diff block, schedule by schedule in the order of their names: a removed
// one with -, an added one with +, a changed one as the old with - and then
// the new with +.
func DescribeSchedules(before, after config.Schedules) string {
	byName := func(s config.Schedules) map[string]config.Schedule {
		m := map[string]config.Schedule{}
		for _, sc := range s.Schedules {
			m[sc.Name] = sc
		}
		return m
	}
	bm, am := byName(before), byName(after)
	var names []string
	for n := range bm {
		names = append(names, n)
	}
	for n := range am {
		if _, ok := bm[n]; !ok {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	var b strings.Builder
	for _, n := range names {
		old, hadOld := bm[n]
		cur, hasNew := am[n]
		switch {
		case !hadOld:
			scheduleLines(&b, cur, "+")
		case !hasNew:
			scheduleLines(&b, old, "-")
		case !sameSchedule(old, cur):
			scheduleLines(&b, old, "-")
			scheduleLines(&b, cur, "+")
		}
	}
	return b.String()
}
