package core

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
)

// SetImprovePoll changes how often a proposal's session looks at its evals,
// and returns a function that puts the old value back.
func SetImprovePoll(d time.Duration) (restore func()) {
	old := improvePoll
	improvePoll = d
	return func() { improvePoll = old }
}

// ImprovePurpose is the model purpose of the proposing call.
const ImprovePurpose = purposeImprove

// FlagEvidence is the flags a proposal for skill in scope reads since from.
func (e *Engine) FlagEvidence(ctx context.Context, scope, skill string, from time.Time) ([]store.Flag, error) {
	return e.flagEvidence(ctx, scope, skill, from)
}
