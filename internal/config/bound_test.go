package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBoundProblem(t *testing.T) {
	price := &Price{InputPerMTok: 3, OutputPerMTok: 15}
	priced := ModelSettings{Tiers: map[string]Tier{"fast": {Price: price}, "strong": {Price: price}},
		Budgets: Budgets{PerSessionUSD: 2}}
	assert.Empty(t, priced.BoundProblem(), "every tier priced and a per-session budget")
	assert.Empty(t, priced.BoundProblem("strong"))

	noBudget := priced
	noBudget.Budgets.PerSessionUSD = 0
	assert.Contains(t, noBudget.BoundProblem("fast"), "no per-session budget")

	unpriced := ModelSettings{Tiers: map[string]Tier{"fast": {Price: price}, "strong": {}}, Budgets: Budgets{PerSessionUSD: 2}}
	assert.Contains(t, unpriced.BoundProblem(), "the tier strong has no price", "with no tier named, all are checked")
	assert.Empty(t, unpriced.BoundProblem("fast"), "only the named tiers are checked")
	assert.Contains(t, unpriced.BoundProblem("huge"), "does not define it")
}
