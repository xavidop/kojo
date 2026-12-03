package sandbox

import (
	"fmt"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Validate checks that every quantity r names parses and is more than zero.
func (r Resources) Validate() error {
	for _, q := range []struct{ name, value string }{{"cpu", r.CPU}, {"memory", r.Memory}, {"disk", r.Disk}} {
		if q.value == "" {
			continue
		}
		v, err := resource.ParseQuantity(q.value)
		if err != nil {
			return fmt.Errorf("%s %q: %w", q.name, q.value, err)
		}
		if v.Sign() <= 0 {
			return fmt.Errorf("%s %q: must be more than zero", q.name, q.value)
		}
	}
	return nil
}

// Capped bounds r by limit, quantity by quantity: a CPU, memory or disk that
// r asks for and that is more than limit's becomes limit's. A quantity that
// limit leaves empty, or that r does not ask for, stays as it is: the cap
// lowers what a kit asks for and never adds a request. lowered describes each
// quantity it lowered ("cpu 8 -> 1"), for the driver's log.
func (r Resources) Capped(limit Resources) (capped Resources, lowered []string, err error) {
	capped = r
	for _, q := range []struct {
		name  string
		want  *string
		limit string
	}{
		{"cpu", &capped.CPU, limit.CPU},
		{"memory", &capped.Memory, limit.Memory},
		{"disk", &capped.Disk, limit.Disk},
	} {
		v, low, err := CapQuantity(*q.want, q.limit)
		if err != nil {
			return r, nil, fmt.Errorf("resources.%s: %w", q.name, err)
		}
		if low {
			lowered = append(lowered, fmt.Sprintf("%s %s -> %s", q.name, *q.want, v))
			*q.want = v
		}
	}
	return capped, lowered, nil
}

// CapQuantity returns the smaller of want and limit, two quantities in
// Kubernetes syntax, and whether that is limit. When either is empty it
// returns want unchanged, without parsing it.
func CapQuantity(want, limit string) (string, bool, error) {
	if want == "" || limit == "" {
		return want, false, nil
	}
	w, err := resource.ParseQuantity(want)
	if err != nil {
		return want, false, fmt.Errorf("%q: %w", want, err)
	}
	l, err := resource.ParseQuantity(limit)
	if err != nil {
		return want, false, fmt.Errorf("limit %q: %w", limit, err)
	}
	if w.Cmp(l) <= 0 {
		return want, false, nil
	}
	return limit, true, nil
}

// Describe names the CPU and memory of r for an error message: "cpu 4,
// memory 8Gi", or "no cpu or memory request".
func (r Resources) Describe() string {
	switch {
	case r.CPU != "" && r.Memory != "":
		return "cpu " + r.CPU + ", memory " + r.Memory
	case r.CPU != "":
		return "cpu " + r.CPU
	case r.Memory != "":
		return "memory " + r.Memory
	}
	return "no cpu or memory request"
}
