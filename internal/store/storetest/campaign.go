package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/store"
)

func newCampaign(title string, repos ...string) *store.Campaign {
	c := &store.Campaign{Title: title, Task: "move to logger v3", Status: store.CampaignPending, MaxParallel: 5, Pilot: 3,
		Selector: store.CampaignSelector{Repos: repos}, Repos: repos, Author: "ana", AuthorEmail: "ana@example.com",
		Estimate: store.CampaignEstimate{PerSessionUSD: 2, MaxCostUSD: 2 * float64(len(repos))}}
	for _, r := range repos {
		c.Items = append(c.Items, store.CampaignItem{Repo: r, State: store.ItemPending})
	}
	return c
}

// testCampaigns: a campaign comes back as it was stored; listings are newest
// first, filtered by status and limited.
func testCampaigns(t *testing.T, s store.Store) {
	ctx := context.Background()
	_, err := s.GetCampaign(ctx, "cmp_missing")
	require.ErrorIs(t, err, store.ErrNotFound)

	first := newCampaign("logger v3", "forgejo/acme/api", "forgejo/acme/web")
	first.Inputs = map[string]string{"VERSION": "3"}
	first.Skipped = []store.CampaignSkip{{Repo: "forgejo/acme/docs", Reason: "repository is not enabled"}}
	require.NoError(t, s.CreateCampaign(ctx, first))
	require.NotEmpty(t, first.ID)
	assert.Contains(t, first.ID, "cmp_")
	assert.False(t, first.CreatedAt.IsZero())
	assert.False(t, first.UpdatedAt.IsZero())

	got, err := s.GetCampaign(ctx, first.ID)
	require.NoError(t, err)
	assert.Equal(t, "logger v3", got.Title)
	assert.Equal(t, []string{"forgejo/acme/api", "forgejo/acme/web"}, got.Repos)
	assert.Equal(t, map[string]string{"VERSION": "3"}, got.Inputs)
	assert.Equal(t, first.Skipped, got.Skipped)
	assert.Equal(t, first.Items, got.Items)
	assert.Equal(t, "ana@example.com", got.AuthorEmail)
	assert.InDelta(t, 4, got.Estimate.MaxCostUSD, 1e-9)

	second := newCampaign("base image", "forgejo/acme/api")
	require.NoError(t, s.CreateCampaign(ctx, second))
	third := newCampaign("rename key", "forgejo/acme/web")
	third.Status = store.CampaignRunning
	require.NoError(t, s.CreateCampaign(ctx, third))

	list, err := s.ListCampaigns(ctx, store.CampaignFilter{})
	require.NoError(t, err)
	require.Len(t, list, 3)
	assert.Equal(t, []string{third.ID, second.ID, first.ID}, campaignIDs(list), "newest first")

	running, err := s.ListCampaigns(ctx, store.CampaignFilter{Status: store.CampaignRunning})
	require.NoError(t, err)
	assert.Equal(t, []string{third.ID}, campaignIDs(running))

	limited, err := s.ListCampaigns(ctx, store.CampaignFilter{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, []string{third.ID, second.ID}, campaignIDs(limited))

	next, err := s.ListCampaigns(ctx, store.CampaignFilter{Limit: 2, Before: second.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{first.ID}, campaignIDs(next), "Before pages on from the last ID of a page")
	pending, err := s.ListCampaigns(ctx, store.CampaignFilter{Status: store.CampaignPending, Before: third.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{second.ID, first.ID}, campaignIDs(pending))
}

func campaignIDs(list []store.Campaign) []string {
	out := make([]string, 0, len(list))
	for _, c := range list {
		out = append(out, c.ID)
	}
	return out
}

// testCampaignUpdate: what fn leaves is saved and listed by its new status;
// an error from fn changes nothing.
func testCampaignUpdate(t *testing.T, s store.Store) {
	ctx := context.Background()
	c := newCampaign("logger v3", "forgejo/acme/api", "forgejo/acme/web")
	require.NoError(t, s.CreateCampaign(ctx, c))
	before, err := s.GetCampaign(ctx, c.ID)
	require.NoError(t, err)

	_, err = s.UpdateCampaign(ctx, "cmp_missing", func(*store.Campaign) error { return nil })
	require.ErrorIs(t, err, store.ErrNotFound)

	refused := errors.New("not pending")
	_, err = s.UpdateCampaign(ctx, c.ID, func(c *store.Campaign) error {
		c.Status = store.CampaignCancelled
		return refused
	})
	require.ErrorIs(t, err, refused)
	unchanged, err := s.GetCampaign(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, store.CampaignPending, unchanged.Status, "an error from fn changes nothing")

	time.Sleep(5 * time.Millisecond)
	updated, err := s.UpdateCampaign(ctx, c.ID, func(c *store.Campaign) error {
		c.Status = store.CampaignRunning
		c.ConfirmedBy, c.MaxCostUSD = "ben", 4
		c.Items[0].State = store.ItemStarted
		c.Items[0].Sessions = append(c.Items[0].Sessions, "ses_1")
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, store.CampaignRunning, updated.Status)
	assert.True(t, updated.UpdatedAt.After(before.UpdatedAt), "UpdatedAt moves")
	assert.Equal(t, before.CreatedAt.Unix(), updated.CreatedAt.Unix(), "CreatedAt stays")

	got, err := s.GetCampaign(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, "ben", got.ConfirmedBy)
	assert.Equal(t, []string{"ses_1"}, got.Items[0].Sessions)
	assert.Equal(t, "ses_1", got.Items[0].Session())

	running, err := s.ListCampaigns(ctx, store.CampaignFilter{Status: store.CampaignRunning})
	require.NoError(t, err)
	assert.Equal(t, []string{c.ID}, campaignIDs(running), "the listing follows the new status")
	pending, err := s.ListCampaigns(ctx, store.CampaignFilter{Status: store.CampaignPending})
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// testCampaignUpdateSerializes: updates of one campaign run one at a time,
// so none is lost; fn may call the store.
func testCampaignUpdateSerializes(t *testing.T, s store.Store) {
	ctx := context.Background()
	c := newCampaign("many writers")
	require.NoError(t, s.CreateCampaign(ctx, c))
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.UpdateCampaign(ctx, c.ID, func(c *store.Campaign) error {
				// A store call inside fn, as the feeder's Enqueue is.
				if _, err := s.ListSessions(ctx, store.SessionFilter{Limit: 1}); err != nil {
					return err
				}
				c.Items = append(c.Items, store.CampaignItem{Repo: fmt.Sprintf("forgejo/acme/r%d", i), State: store.ItemPending})
				return nil
			})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	got, err := s.GetCampaign(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, got.Items, n, "every update is kept")
	seen := map[string]bool{}
	for _, it := range got.Items {
		seen[it.Repo] = true
	}
	assert.Len(t, seen, n)
}

// testCampaignTryUpdate: TryUpdateCampaign runs nothing while another update
// holds the campaign, and an update of one campaign holds no other.
func testCampaignTryUpdate(t *testing.T, s store.Store) {
	ctx := context.Background()
	a := newCampaign("held", "forgejo/acme/api")
	require.NoError(t, s.CreateCampaign(ctx, a))
	b := newCampaign("free", "forgejo/acme/web")
	require.NoError(t, s.CreateCampaign(ctx, b))

	_, err := s.TryUpdateCampaign(ctx, "cmp_missing", func(*store.Campaign) error { return nil })
	require.ErrorIs(t, err, store.ErrNotFound)

	inside, gate := make(chan struct{}), make(chan struct{})
	release := releaseOnce(t, gate)
	held := make(chan error, 1)
	go func() {
		_, err := s.UpdateCampaign(ctx, a.ID, func(c *store.Campaign) error {
			close(inside)
			<-gate
			c.Title = "held and changed"
			return nil
		})
		held <- err
	}()
	<-inside

	ran := false
	_, err = s.TryUpdateCampaign(ctx, a.ID, func(*store.Campaign) error {
		ran = true
		return nil
	})
	require.ErrorIs(t, err, store.ErrLocked)
	assert.False(t, ran, "nothing runs on a held campaign")

	other, err := s.TryUpdateCampaign(ctx, b.ID, func(c *store.Campaign) error {
		c.Status = store.CampaignRunning
		return nil
	})
	require.NoError(t, err, "another campaign is not held")
	assert.Equal(t, store.CampaignRunning, other.Status)

	release()
	require.NoError(t, <-held)
	got, err := s.TryUpdateCampaign(ctx, a.ID, func(c *store.Campaign) error {
		c.Status = store.CampaignRunning
		return nil
	})
	require.NoError(t, err, "a released campaign is updated")
	assert.Equal(t, "held and changed", got.Title, "and it reads what the holder wrote")
}

// testCampaignSessions: sessions name their campaign, and the filter lists
// one campaign's.
func testCampaignSessions(t *testing.T, s store.Store) {
	ctx := context.Background()
	inA := req("logger v3")
	inA.Kind, inA.Campaign = store.KindCampaign, "cmp_a"
	a, err := s.Enqueue(ctx, inA)
	require.NoError(t, err)
	inB := req("base image")
	inB.Kind, inB.Campaign = store.KindCampaign, "cmp_b"
	_, err = s.Enqueue(ctx, inB)
	require.NoError(t, err)
	_, err = s.Enqueue(ctx, req("not a campaign"))
	require.NoError(t, err)

	list, err := s.ListSessions(ctx, store.SessionFilter{Campaign: "cmp_a"})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, a.ID, list[0].ID)
	assert.Equal(t, "cmp_a", list[0].Request.Campaign)
	assert.Equal(t, store.KindCampaign, list[0].Trigger)

	none, err := s.ListSessions(ctx, store.SessionFilter{Campaign: "cmp_c"})
	require.NoError(t, err)
	assert.Empty(t, none)

	// One attempt's session, by its dedupe key.
	attempt := req("logger v3, again")
	attempt.Kind, attempt.Campaign, attempt.DedupeKey = store.KindCampaign, "cmp_a", "campaign:cmp_a:forgejo/acme/api:2"
	second, err := s.Enqueue(ctx, attempt)
	require.NoError(t, err)
	byKey, err := s.ListSessions(ctx, store.SessionFilter{DedupeKey: attempt.DedupeKey})
	require.NoError(t, err)
	require.Len(t, byKey, 1)
	assert.Equal(t, second.ID, byKey[0].ID)
	other, err := s.ListSessions(ctx, store.SessionFilter{DedupeKey: "campaign:cmp_a:forgejo/acme/api:3"})
	require.NoError(t, err)
	assert.Empty(t, other)
}
