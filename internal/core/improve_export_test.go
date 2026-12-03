package core

import "time"

// SetImprovePoll changes how often a proposal's session looks at its evals,
// and returns a function that puts the old value back.
func SetImprovePoll(d time.Duration) (restore func()) {
	old := improvePoll
	improvePoll = d
	return func() { improvePoll = old }
}

// ImprovePurpose is the model purpose of the proposing call.
const ImprovePurpose = purposeImprove
