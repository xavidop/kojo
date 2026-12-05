package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// spentAt records a model step of cost USD that started at t, in a session
// of repo.
func spentAt(t *testing.T, st store.Store, repo string, at time.Time, cost float64) *store.Step {
	t.Helper()
	ctx := context.Background()
	ses, err := st.Enqueue(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Repo: repo, Text: "x"})
	require.NoError(t, err)
	step := &store.Step{SessionID: ses.ID, Kind: store.StepModel, Name: "m", Status: "ok", StartedAt: at, CostUSD: cost}
	require.NoError(t, st.AppendStep(ctx, step))
	return step
}

// The month's spend is a cached reading of the month up to an hour ago plus
// a fresh reading of the steps since: a call that started minutes ago and
// records its cost when it ends is counted, and the month starts at 00:00
// UTC on the first.
func TestMonthlySpendReadsTheCacheAndTheLastHours(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	e := &Engine{Store: st}
	const api = "github/acme/api"
	now := time.Now().UTC()
	start := monthStart(now)

	if now.Sub(start) > 3*time.Hour {
		spentAt(t, st, api, now.Add(-3*time.Hour), 1)
	} else {
		spentAt(t, st, api, start, 1)
	}
	spentAt(t, st, api, start.Add(-time.Second), 50) // last month
	w, err := e.spend(ctx, need{month: true})
	require.NoError(t, err)
	assert.InDelta(t, 1, w.Month[api], 1e-9)

	// A call that started a few minutes ago ends now, with its cost: the
	// cached base does not cover it, the fresh reading does.
	late := spentAt(t, st, api, now.Add(-5*time.Minute), 0)
	late.CostUSD = 2
	require.NoError(t, st.UpdateStep(ctx, late))
	w, err = e.spend(ctx, need{day: true, byRepo: true, month: true})
	require.NoError(t, err)
	assert.InDelta(t, 3, w.Month[api], 1e-9)
	assert.InDelta(t, 3, w.Day[api], 1e-9, "the last 24 hours, read in full")
}

func TestMonthBaseIsKeptAndRenewed(t *testing.T) {
	ctx := context.Background()
	st := memory.New()
	const api = "github/acme/api"
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	spentAt(t, st, api, start.Add(10*time.Minute), 1)
	spentAt(t, st, api, start.Add(150*time.Minute), 4)

	var c spendCache
	// Half an hour into the month: nothing is old enough to cache.
	base, until, err := c.monthBase(ctx, st.SpendByRepo, start, start.Add(30*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, base)
	assert.Equal(t, start, until)

	// Three hours in, the base is read again up to an hour ago.
	base, until, err = c.monthBase(ctx, st.SpendByRepo, start, start.Add(3*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, start.Add(2*time.Hour), until)
	assert.Equal(t, map[string]float64{api: 1}, base)

	// Kept for an hour more; the steps after until come from the fresh
	// reading.
	_, kept, err := c.monthBase(ctx, st.SpendByRepo, start, start.Add(4*time.Hour))
	require.NoError(t, err)
	assert.Equal(t, until, kept)
	_, renewed, err := c.monthBase(ctx, st.SpendByRepo, start, start.Add(4*time.Hour+time.Minute))
	require.NoError(t, err)
	assert.Equal(t, start.Add(3*time.Hour+time.Minute), renewed)

	// A new month starts from nothing.
	next := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	base, until, err = c.monthBase(ctx, st.SpendByRepo, next, next.Add(10*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, base)
	assert.Equal(t, next, until)
}
