package config

import (
	"fmt"
	"sort"
)

// BoundProblem says why the per-session budget does not bound what a
// session costs when its model calls use the named tiers, or "" when it
// does. With no tier named, every tier settings/models defines is checked:
// a session the orchestrator runs may use any of them. A tier without a
// price costs 0, so no budget stops its calls.
func (m ModelSettings) BoundProblem(tiers ...string) string {
	if m.Budgets.PerSessionUSD <= 0 {
		return "settings/models sets no per-session budget (budgets.per_session_usd): without one nothing bounds what a session costs"
	}
	if len(tiers) == 0 {
		for name := range m.Tiers {
			tiers = append(tiers, name)
		}
		sort.Strings(tiers)
	}
	for _, name := range tiers {
		t, ok := m.Tiers[name]
		switch {
		case !ok:
			return fmt.Sprintf("the tier %s is used, but settings/models does not define it", name)
		case t.Price == nil:
			return fmt.Sprintf("the tier %s has no price: its calls cost 0, so the per-session budget does not bound them", name)
		}
	}
	return ""
}
