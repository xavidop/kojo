package core

import "context"

// FeedCampaigns exposes the feeder's pass to the tests of package
// core_test, which drive it instead of the scheduler's tick.
func (e *Engine) FeedCampaigns(ctx context.Context) error { return e.feedCampaigns(ctx) }
